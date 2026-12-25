//! Development latency samples contain only the operation name and elapsed time.
use crate::{bad, App, Reply};
use anyhow::{ensure, Result};
use axum::{
    extract::{rejection::JsonRejection, State},
    http::StatusCode,
    response::IntoResponse,
    Json,
};
use rusqlite::{params, Connection};
use serde_json::{json, Value};

const NAMES: [&str; 5] = ["ocr", "metadata", "embedding", "rerank", "search"];
const MAX_SEARCH_MS: f64 = 30.0 * 60.0 * 1000.0;

pub fn init(c: &Connection) -> Result<()> {
    // Keep the same rolling window for samples inserted by offline OCR workers.
    c.execute_batch(
        "CREATE TABLE IF NOT EXISTS latency_samples (
            id INTEGER PRIMARY KEY,
            name TEXT NOT NULL CHECK (name IN ('ocr','metadata','embedding','rerank','search')),
            duration_ms REAL NOT NULL CHECK (duration_ms BETWEEN 0 AND 1.7976931348623157e308)
        );
        CREATE INDEX IF NOT EXISTS latency_by_name ON latency_samples(name,id);
        CREATE TRIGGER IF NOT EXISTS trim_latency_samples
        AFTER INSERT ON latency_samples BEGIN
            DELETE FROM latency_samples WHERE name=NEW.name AND id <= (
                SELECT id FROM latency_samples WHERE name=NEW.name
                ORDER BY id DESC LIMIT 1 OFFSET 10000
            );
        END;",
    )?;
    Ok(())
}

pub fn record(c: &Connection, name: &str, duration_ms: f64) -> Result<()> {
    ensure!(
        duration_ms.is_finite() && duration_ms >= 0.0,
        "Invalid latency"
    );
    c.execute(
        "INSERT INTO latency_samples(name,duration_ms) VALUES(?,?)",
        params![name, duration_ms],
    )?;
    Ok(())
}

// Linear interpolation on zero-based ranks. The integer remainder makes
// exact ranks, including every percentile of a singleton, unambiguous.
fn percentile(sorted: &[f64], percent: usize) -> Option<f64> {
    let rank = sorted.len().checked_sub(1)? * percent;
    let i = rank / 100;
    let low = sorted[i];
    let high = sorted[rank.div_ceil(100)];
    Some(low + (high - low) * ((rank % 100) as f64 / 100.0))
}

fn summary(c: &mut Connection) -> Result<Value> {
    let tx = c.transaction()?;
    let mut metrics = Vec::with_capacity(NAMES.len());
    {
        let mut query = tx
            .prepare("SELECT duration_ms FROM latency_samples WHERE name=? ORDER BY duration_ms")?;
        for name in NAMES {
            let samples = query
                .query_map([name], |r| r.get::<_, f64>(0))?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            metrics.push(json!({
                "name":name,
                "count":samples.len(),
                "p25":percentile(&samples,25),
                "p50":percentile(&samples,50),
                "p75":percentile(&samples,75),
                "p90":percentile(&samples,90),
                "p99":percentile(&samples,99),
            }));
        }
    }
    tx.commit()?;
    Ok(json!({"metrics":metrics, "unit":"ms"}))
}

fn report(c: &mut Connection) -> Result<Value> {
    let mut data = summary(c)?;
    data["refresh"]=c.query_row("SELECT count(*),count(*) FILTER(WHERE state='staged'),count(*) FILTER(WHERE state='applied'),count(*) FILTER(WHERE state='failed') FROM ocr_refresh",[],|r| {
        Ok(json!({"total":r.get::<_,usize>(0)?,"staged":r.get::<_,usize>(1)?,"applied":r.get::<_,usize>(2)?,"failed":r.get::<_,usize>(3)?}))
    })?;
    data["pending_chunks"] = json!(c.query_row(
        "SELECT count(*) FROM pending_embeddings",
        [],
        |r| r.get::<_, usize>(0)
    )?);
    Ok(data)
}

pub async fn get(State(app): State<App>) -> Reply {
    Ok(Json(app.db(report).await?).into_response())
}

fn search_duration(payload: &Value) -> Option<f64> {
    let fields = payload.as_object()?;
    let elapsed = fields.get("duration_ms")?.as_f64()?;
    (fields.len() == 1 && (0.0..=MAX_SEARCH_MS).contains(&elapsed)).then_some(elapsed)
}

pub async fn search(State(app): State<App>, payload: Result<Json<Value>, JsonRejection>) -> Reply {
    let duration_ms = payload
        .ok()
        .and_then(|Json(value)| search_duration(&value))
        .ok_or_else(|| bad("Expected only duration_ms between 0 and 1800000"))?;
    app.db(move |c| record(c, "search", duration_ms)).await?;
    Ok(StatusCode::NO_CONTENT.into_response())
}
