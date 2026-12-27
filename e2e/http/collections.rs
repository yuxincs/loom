//! Collection API operations used by both HTTP workflows and regressions.
use crate::harness::Backend;
use anyhow::{ensure, Context, Result};
use serde_json::{json, Value};
use tokio::time::{sleep, Duration, Instant};

pub(super) async fn save(
    app: &Backend,
    id: Option<i64>,
    name: &str,
    description: &str,
) -> Result<i64> {
    let url = format!("{}/collections", app.url);
    let request = match id {
        Some(id) => app.http.put(format!("{url}/{id}")),
        None => app.http.post(url),
    };
    let response = request
        .json(&json!({"name":name,"description":description}))
        .send()
        .await?;
    ensure!(response.status() == if id.is_some() { 200 } else { 201 });
    let saved = response.json::<Value>().await?;
    let key = saved["id"].as_i64().context("missing collection ID")?;
    ensure!(id.is_none_or(|id| id == key) && saved["name"] == name.trim());
    Ok(key)
}

pub(super) async fn set_member(app: &Backend, id: i64, doc: i64, include: bool) -> Result<()> {
    let url = format!("{}/collections/{id}/documents/{doc}", app.url);
    let req = if include {
        app.http.put(url)
    } else {
        app.http.delete(url)
    };
    ensure!(req.send().await?.status() == 204);
    Ok(())
}

pub(super) async fn settled(app: &Backend) -> Result<Value> {
    let deadline = Instant::now() + Duration::from_secs(15);
    loop {
        let state = app.json("/collections").await?;
        let rows = state["collections"]
            .as_array()
            .context("missing collections")?;
        if rows.iter().all(|row| row["pending"] == 0) {
            return Ok(state["collections"].clone());
        }
        ensure!(
            Instant::now() < deadline,
            "collection matching timeout: {state}"
        );
        sleep(Duration::from_millis(50)).await;
    }
}
