//! Document operations shared by the HTTP driver and protocol checks.
use crate::harness::Backend;
use anyhow::{ensure, Context, Result};
use reqwest::RequestBuilder;
use serde_json::Value;
use tokio::time::{sleep, Duration, Instant};

pub(super) async fn request(req: RequestBuilder, expected: u16) -> Result<Value> {
    let response = req.send().await?;
    let status = response.status().as_u16();
    let body: Value = response.json().await?;
    ensure!(
        status == expected,
        "expected HTTP {expected}, got {status}: {body}"
    );
    Ok(body)
}

pub(super) fn page_text(doc: &Value, page: usize) -> Result<String> {
    let range = &doc["page_ranges"][page - 1];
    let start = range["start"].as_u64().context("page start")? as usize;
    let end = range["end"].as_u64().context("page end")? as usize;
    ensure!(range["page"] == page && start <= end);
    let body = doc["content"].as_str().context("transcript")?;
    ensure!(end <= body.chars().count());
    Ok(body.chars().skip(start).take(end - start).collect())
}

pub(super) async fn revision_bytes(app: &Backend, doc: &Value, resource: &str) -> Result<Vec<u8>> {
    let path = format!("/documents/{}/{resource}", doc["id"]);
    let revision = doc["revision"].as_str().context("missing revision")?;
    Ok(app
        .get(&path)
        .query(&[("revision", revision)])
        .send()
        .await?
        .error_for_status()?
        .bytes()
        .await?
        .to_vec())
}

// Waiting for indexed chunks alone would succeed on the previous generation.
pub(super) async fn wait_for_reprocess(app: &Backend, id: i64) -> Result<Value> {
    let deadline = Instant::now() + Duration::from_secs(15);
    loop {
        let doc = app.json(&format!("/documents/{id}")).await?;
        if doc["status"] != "processing" && doc.get("processing_stage").is_none() {
            return Ok(doc);
        }
        ensure!(Instant::now() < deadline, "reprocess timed out: {doc}");
        sleep(Duration::from_millis(50)).await;
    }
}
