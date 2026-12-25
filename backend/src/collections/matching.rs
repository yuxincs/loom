//! Compare every document with every applicable description. A passage must
//! clear an absolute cutoff, even if it is the highest-scoring candidate.
use crate::{inference::Client, ranking, worker::wait_for, App};
use anyhow::Result;
use rusqlite::{params, Connection, OptionalExtension, Transaction, TransactionBehavior};
use std::{ops::Range, time::Duration};

// Calibrated on synthetic passages using raw BGE logits.
// Revisit this cutoff when changing the BGE checkpoint or score scale.
const MATCH_CUTOFF: f64 = -3.75;
// These are long passages with durable checkpoints. Their batch size is
// independent of the number of short snippets reranked during search.
const MATCH_BATCH: usize = 10;

struct Job {
    id: i64,
    passages: Range<usize>,
    next_ordinal: Option<i64>,
}

struct Batch {
    description: String,
    inputs: Vec<String>,
    jobs: Vec<Job>,
}

// Pack up to one reranker request for a single description. Read the jobs,
// description and chunks in one snapshot, releasing it before calling AI.
fn next(c: &mut Connection, after: i64) -> Result<Option<Batch>> {
    let tx = c.transaction()?;
    let Some((collection, description)) = tx
        .query_row(
            "SELECT collection_id,description FROM collection_jobs j
         JOIN collections c ON c.id=j.collection_id WHERE j.id>? ORDER BY j.id LIMIT 1",
            [after],
            |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?
    else {
        return Ok(None);
    };
    let mut batch = Batch {
        description,
        inputs: Vec::new(),
        jobs: Vec::new(),
    };
    let mut pending = tx.prepare(
        "SELECT id, document_id, next_ordinal FROM collection_jobs
         WHERE collection_id=? AND id>? ORDER BY id LIMIT ?",
    )?;
    let mut passages = tx.prepare(
        "SELECT ordinal, context||text FROM document_chunks
         WHERE document_id=? AND ordinal>=? ORDER BY ordinal LIMIT ?",
    )?;
    let mut jobs = pending.query(params![collection, after, MATCH_BATCH])?;
    while let Some(job) = jobs.next()? {
        let id: i64 = job.get(0)?;
        let doc: i64 = job.get(1)?;
        let first: i64 = job.get(2)?;
        let start = batch.inputs.len();
        // Read one extra ordinal to know where to resume a long document.
        let mut rows = passages.query(params![doc, first, MATCH_BATCH - start + 1])?;
        let mut next_ordinal = None;
        while let Some(row) = rows.next()? {
            if batch.inputs.len() == MATCH_BATCH {
                next_ordinal = Some(row.get(0)?);
                break;
            }
            batch.inputs.push(row.get(1)?);
        }
        batch.jobs.push(Job {
            id,
            passages: start..batch.inputs.len(),
            next_ordinal,
        });
        if batch.inputs.len() == MATCH_BATCH {
            break;
        }
    }
    Ok(Some(batch))
}

fn apply(tx: &Transaction, jobs: Vec<Job>, scores: Vec<f64>) -> Result<()> {
    for job in jobs {
        if scores[job.passages]
            .iter()
            .any(|&score| score > MATCH_CUTOFF)
        {
            // A manual decision, changed OCR, edited description or deletion
            // removes the exact ticket. A stale response then inserts nothing.
            tx.execute(
                "INSERT INTO collection_members(collection_id,document_id,source)
                 SELECT collection_id,document_id,'automatic' FROM collection_jobs WHERE id=?",
                [job.id],
            )?;
        } else if let Some(ordinal) = job.next_ordinal {
            tx.execute(
                "UPDATE collection_jobs SET next_ordinal=? WHERE id=?",
                [ordinal, job.id],
            )?;
            continue;
        }
        tx.execute("DELETE FROM collection_jobs WHERE id=?", [job.id])?;
    }
    Ok(())
}

async fn advance(app: &App, client: Client, after: &mut i64) -> Result<bool> {
    let cursor = *after;
    let Some(batch) = app.db(move |c| next(c, cursor)).await? else {
        // Wrap around to any partial or failed jobs, then sleep if empty.
        *after = 0;
        return Ok(cursor != 0);
    };
    *after = batch.jobs.last().unwrap().id;
    let scores = if batch.inputs.is_empty() {
        Vec::new()
    } else {
        ranking::scores(
            app,
            &client,
            &batch.description,
            &batch.inputs,
            Duration::from_secs(60),
        )
        .await?
    };
    let models = app.models.clone();
    app.db(move |c| {
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        if client.same_reranker(&models.client()) {
            apply(&tx, batch.jobs, scores)?;
        }
        tx.commit()?;
        Ok(())
    })
    .await?;
    Ok(true)
}

// This worker never holds up ingestion or embedding. Committed jobs survive
// AI outages and restarts. There is no timer when the queue is empty.
pub async fn worker(app: App) {
    let mut after = 0;
    let mut delay = Duration::from_secs(2);
    loop {
        let (client, changed) = app.models.matching();
        if !client.rerank_enabled() {
            after = 0;
            app.collection_wake.notified().await;
            continue;
        }
        let Some(result) = changed
            .run_until_cancelled(advance(&app, client, &mut after))
            .await
        else {
            after = 0;
            delay = Duration::from_secs(2);
            continue;
        };
        match result {
            Ok(true) => continue,
            Ok(false) => {
                delay = Duration::from_secs(2);
                app.collection_wake.notified().await;
            }
            Err(error) => {
                eprintln!("Collection matching deferred: {error:#}");
                wait_for(&app.collection_wake, Some(delay)).await;
                delay = (delay * 2).min(Duration::from_secs(60));
            }
        }
    }
}
