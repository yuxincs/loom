//! Combine BM25 and dense candidates, then rerank the leading search pool.

pub mod budget;
mod relevance;

use crate::{inference::Client, App};
use anyhow::{ensure, Result};
pub use relevance::{
    candidates, passage, register_cosine, snippet_with_start, Pool, Selection, POOL,
};
use rusqlite::{params, Connection, OptionalExtension};
use serde_json::Value;
use std::time::{Duration, Instant};

/// Ask FTS5 for the first matching OCR token when there is no vector
/// passage. This respects its word boundaries, identifier phrases and
/// diacritic folding. An exact title or a date may have no body match.
pub fn keyword_snippet(
    db: &Connection,
    id: i64,
    body: &str,
    query: &str,
) -> Result<(String, Option<std::ops::Range<usize>>)> {
    // instr counts Unicode scalar values for TEXT. Only the first marker
    // matters, so no preceding insertion can have shifted its position.
    let marker = "\u{1}\u{2}";
    let expression = relevance::match_expression(query, false);
    let anchor: Option<usize> = if expression.is_empty() || body.contains(marker) {
        None
    } else {
        db.prepare_cached(
            "SELECT NULLIF(instr(highlight(documents_fts, 1, ?3, ''), ?3), 0) - 1
             FROM documents_fts WHERE rowid=?1 AND documents_fts MATCH ?2",
        )?
        .query_row(params![id, expression, marker], |r| r.get(0))
        .optional()?
        .flatten()
    };
    let (snippet, start) = relevance::snippet_at(body, anchor.unwrap_or(0));
    let range = anchor.map(|_| start..start + snippet.chars().count());
    Ok((snippet, range))
}

// Search and smart collections share the same validation and score scale.
pub async fn scores(
    app: &App,
    client: &Client,
    q: &str,
    inputs: &[String],
    timeout: Duration,
) -> Result<Vec<f64>> {
    ensure!((1..=POOL).contains(&inputs.len()));
    let start = Instant::now();
    let scores = client.rerank(q, inputs, (start + timeout).into()).await?;
    app.latency("rerank", start).await;
    Ok(scores)
}

pub async fn rerank(
    app: &App,
    client: &Client,
    q: &str,
    documents: &mut [Value],
    deadline: tokio::time::Instant,
) -> Result<()> {
    if documents.len() < 2 || tokio::time::Instant::now() >= deadline {
        return Ok(());
    }
    let inputs = relevance::inputs(documents);
    let start = Instant::now();
    let scores = client.rerank(q, &inputs, deadline).await?;
    tokio::spawn(app.latency("rerank", start));
    relevance::apply(q, documents, &scores);
    Ok(())
}
