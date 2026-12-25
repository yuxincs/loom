//! Search logic shared by the server and offline reranker evaluations.
use anyhow::Result;
use rusqlite::{functions::FunctionFlags, params, Connection};
use serde_json::Value;
use std::collections::{HashMap, HashSet};

fn cosine(a: &[u8], b: &[u8]) -> Option<f64> {
    if a.len() != b.len() || a.is_empty() || !a.len().is_multiple_of(4) {
        return None;
    }
    let (mut x, mut y, mut xy) = (0., 0., 0.);
    for (&u, &v) in a.as_chunks::<4>().0.iter().zip(b.as_chunks::<4>().0) {
        let u = f32::from_le_bytes(u) as f64;
        let v = f32::from_le_bytes(v) as f64;
        x += u * u;
        y += v * v;
        xy += u * v;
    }
    let score = xy / (x * y).sqrt();
    score.is_finite().then_some(score)
}
pub fn register_cosine(c: &Connection) -> Result<()> {
    c.create_scalar_function(
        "cosine",
        2,
        FunctionFlags::SQLITE_DETERMINISTIC | FunctionFlags::SQLITE_UTF8,
        |ctx| Ok(cosine(ctx.get_raw(0).as_blob()?, ctx.get_raw(1).as_blob()?)),
    )?;
    Ok(())
}

/// Number of unique documents sent to the search reranker, independent of page size.
pub const POOL: usize = 50;
pub struct Candidate {
    pub id: i64,
    title: String,
    date: String,
    pub(crate) lexical: Option<f64>,
    pub(crate) semantic: Option<f64>,
    pub(crate) score: f64,
}

/// Treat input as literal terms, including words like NOT and NEAR. A single
/// identifier such as AC-105 should match adjacent tokens in the same field.
pub fn match_expression(q: &str, strict: bool) -> String {
    let terms = q
        .split(|c: char| !c.is_alphanumeric())
        .filter(|s| !s.is_empty());
    if q.chars().any(char::is_numeric)
        && q.chars()
            .all(|c| c.is_alphanumeric() || matches!(c, '-' | '_' | '/' | '.'))
    {
        return format!("\"{}\"", terms.collect::<Vec<_>>().join(" "));
    }
    let mut seen = HashSet::new();
    terms
        .filter(|term| seen.insert(term.to_lowercase()))
        .map(|term| format!("\"{term}\""))
        .collect::<Vec<_>>()
        .join(if strict { " AND " } else { " OR " })
}

// Scale only scores present in the filtered result set. A constant signal
// contributes equally to every match, including a single matching document.
fn score_range(values: impl Iterator<Item = f64>) -> (f64, f64) {
    values.fold((f64::INFINITY, f64::NEG_INFINITY), |(lo, hi), value| {
        (lo.min(value), hi.max(value))
    })
}

fn normalized(value: Option<f64>, (lo, hi): (f64, f64)) -> f64 {
    match value {
        None => 0.,
        Some(_) if lo == hi => 1.,
        Some(x) => (x - lo) / (hi - lo),
    }
}

fn weighted_scores(hits: &mut [Candidate]) {
    let lexical = score_range(hits.iter().filter_map(|h| h.lexical));
    let semantic = score_range(hits.iter().filter_map(|h| h.semantic));
    for hit in hits {
        hit.score = normalized(hit.lexical, lexical) + 2. * normalized(hit.semantic, semantic);
    }
}

pub(super) fn order(hits: &mut [Candidate], sort: &str, q: &str, score: fn(&mut [Candidate])) {
    if matches!(sort, "" | "relevance") && !q.is_empty() {
        score(hits);
        // Use a stable ID only after all relevance signals tie.
        hits.sort_unstable_by(|a, b| {
            (b.title == q)
                .cmp(&(a.title == q))
                .then(b.score.total_cmp(&a.score))
                .then(a.id.cmp(&b.id))
        });
        return;
    }

    // Explicit sorts and browsing the library without a query.
    hits.sort_unstable_by(|a, b| {
        match sort {
            "title" => a.title.cmp(&b.title),
            "oldest" => a.date.cmp(&b.date),
            _ => b.date.cmp(&a.date),
        }
        .then(b.id.cmp(&a.id))
    });
}

#[derive(Default)]
pub struct Selection<'a> {
    pub collection: Option<i64>,
    pub duplicates: bool,
    pub ids: Option<&'a str>,
    pub sort: &'a str,
}

pub struct Pool {
    pub hits: Vec<Candidate>,
    pub best: HashMap<i64, (f64, i64)>,
}

pub(super) fn bm25(c: &Connection, q: &str) -> Result<HashMap<i64, f64>> {
    let expression = match_expression(q, false);
    let mut lexical = HashMap::new();
    if !expression.is_empty() {
        // FTS5 returns the strongest match first in ascending score order.
        // Negate it so both signals rank larger scores higher.
        let mut stmt = c.prepare(
            "SELECT rowid, -bm25(documents_fts,8,1,5,5)
             FROM documents_fts WHERE documents_fts MATCH ?1",
        )?;
        let mut rows = stmt.query([expression])?;
        while let Some(row) = rows.next()? {
            lexical.insert(row.get(0)?, row.get(1)?);
        }
    }
    Ok(lexical)
}

pub fn candidates(
    c: &Connection,
    q: &str,
    model: &str,
    vector: &[u8],
    f: Selection<'_>,
) -> Result<Pool> {
    candidates_with_chunks(c, q, model, vector, f, |_, _, _| {})
}

/// The packing benchmark keeps passage scores from this same retrieval pass.
/// The ordinary caller's empty callback leaves only the best chunk per document.
pub fn candidates_with_chunks(
    c: &Connection,
    q: &str,
    model: &str,
    vector: &[u8],
    f: Selection<'_>,
    observe: impl FnMut(i64, i64, f64),
) -> Result<Pool> {
    let mut pool = select(c, q, model, vector, &f, &bm25(c, q)?, observe)?;
    order(&mut pool.hits, f.sort, q, weighted_scores);
    Ok(pool)
}

pub(super) fn select(
    c: &Connection,
    q: &str,
    model: &str,
    vector: &[u8],
    f: &Selection<'_>,
    lexical_scores: &HashMap<i64, f64>,
    mut observe: impl FnMut(i64, i64, f64),
) -> Result<Pool> {
    let ids = f.ids.map(|s| {
        s.split(',')
            .filter_map(|v| v.parse::<i64>().ok())
            .collect::<HashSet<_>>()
    });
    let mut hits = vec![];
    let mut best = HashMap::<i64, (f64, i64)>::new();
    if !model.is_empty() {
        let mut st = c.prepare(
            "SELECT document_id,ordinal,cosine(vector,?2)
            FROM searchable_chunks WHERE model=?1 AND length(vector)=length(?2)
              AND (?3 IS NULL OR document_id IN
              (SELECT document_id FROM collection_members WHERE collection_id=?3 AND source<>'excluded'))",
        )?;
        let mut rows = st.query(params![model, vector, f.collection])?;
        while let Some(r) = rows.next()? {
            let Some(score) = r.get::<_, Option<f64>>(2)? else {
                continue;
            };
            let id = r.get(0)?;
            let ordinal = r.get(1)?;
            observe(id, ordinal, score);
            let entry = best.entry(id).or_insert((score, ordinal));
            if score > entry.0 || (score == entry.0 && ordinal < entry.1) {
                *entry = (score, ordinal);
            }
        }
    }
    let mut st = c.prepare(
        "SELECT id,title,date FROM documents WHERE (?1 IS NULL OR id IN
         (SELECT document_id FROM collection_members WHERE collection_id=?1 AND source<>'excluded'))
         AND (NOT ?2 OR id IN (SELECT document_id FROM duplicate_documents))",
    )?;
    let mut rows = st.query(params![f.collection, f.duplicates])?;
    while let Some(row) = rows.next()? {
        let id: i64 = row.get("id")?;
        if ids.as_ref().is_some_and(|set| !set.contains(&id)) {
            continue;
        }
        let title = row.get::<_, String>("title")?.to_lowercase();
        let date: String = row.get("date")?;
        let semantic = best.get(&id).map(|(v, _)| *v);
        let lexical = lexical_scores.get(&id).copied();
        if !q.is_empty() && title != q && lexical.is_none() && semantic.is_none() {
            continue;
        }
        hits.push(Candidate {
            id,
            title,
            date,
            lexical,
            semantic,
            score: 0.,
        });
    }
    Ok(Pool { hits, best })
}

pub fn passage(
    c: &Connection,
    best: &HashMap<i64, (f64, i64)>,
    model: &str,
    id: i64,
) -> Result<Option<String>> {
    Ok(if let Some((_, ordinal)) = best.get(&id) {
        Some(c.query_row(
            "SELECT text FROM searchable_chunks WHERE document_id=? AND ordinal=? AND model=?",
            params![id, ordinal, model],
            |r| r.get(0),
        )?)
    } else {
        None
    })
}

// Both the list preview and the reader anchor use the same character range.
pub fn snippet_with_start(excerpt: &str, term: &str) -> (String, usize) {
    let lower = excerpt.to_lowercase();
    let pos = term
        .split_whitespace()
        .filter_map(|t| lower.find(t))
        .min()
        .unwrap_or(0);
    snippet_at(excerpt, lower[..pos].chars().count())
}

pub fn snippet_at(excerpt: &str, anchor: usize) -> (String, usize) {
    let start = anchor.saturating_sub(55);
    (excerpt.chars().skip(start).take(220).collect(), start)
}

pub fn inputs(documents: &[Value]) -> Vec<String> {
    documents
        .iter()
        .map(|doc| {
            ["title", "snippet"]
                .iter()
                .filter_map(|&name| doc[name].as_str())
                .collect::<Vec<_>>()
                .join("\n")
                .chars()
                .take(1500)
                .collect()
        })
        .collect()
}

pub fn apply(q: &str, documents: &mut [Value], scores: &[f64]) {
    if documents.len() < 2 {
        return;
    }
    // Benchmarks may rank a prefix of a larger scored pool. Require a score
    // for every selected document before moving any of them.
    let scores = &scores[..documents.len()];
    // Keep an exact title first, then preserve fused order for tied scores.
    let mut ranked: Vec<_> = documents
        .iter_mut()
        .zip(scores)
        .map(|(doc, &score)| {
            let exact = doc["title"].as_str().is_some_and(|t| t.to_lowercase() == q);
            (exact, score, doc.take())
        })
        .collect();
    ranked.sort_by(|a, b| b.0.cmp(&a.0).then_with(|| b.1.total_cmp(&a.1)));
    for (target, (_, _, doc)) in documents.iter_mut().zip(ranked) {
        *target = doc;
    }
}
