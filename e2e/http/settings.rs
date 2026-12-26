//! Model changes are library-wide. Never mutate the shared search corpus.
use super::collections;
use super::library::vectors;
use crate::{
    harness::{until, Backend, Library},
    models,
};
use anyhow::{ensure, Context, Result};
use reqwest::{RequestBuilder, StatusCode};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::time::Duration;

const PATH: &str = "/settings/models";
const SMALL: &str = "qwen3-embedding-0.6b/last-l2-v1";
const LARGE: &str = "qwen3-embedding-4b/last-l2-v1";

fn put(app: &Backend, body: &Value) -> RequestBuilder {
    app.http.put(format!("{}{PATH}", app.url)).json(body)
}

pub async fn save(app: &Backend, body: &Value) -> Result<Value> {
    let response = put(app, body).send().await?;
    ensure!(
        response.status() == StatusCode::OK,
        "save {body}: {response:?}"
    );
    let saved: Value = response.json().await?;
    ensure!(&saved["overrides"] == body && saved == app.json(PATH).await?);
    Ok(saved)
}

async fn reject(app: &Backend, body: Value) -> Result<()> {
    let status = put(app, &body).send().await?.status();
    ensure!(
        status == StatusCode::BAD_REQUEST,
        "expected 400 for {body}, got {status}"
    );
    Ok(())
}

pub async fn legacy(app: &Backend) -> Result<()> {
    let settings = app.json(PATH).await?;
    ensure!(settings["effective"] == json!({}) && settings["overrides"] == json!({}));
    let roles = settings["legacy_roles"]
        .as_array()
        .context("legacy roles")?;
    ensure!(roles.len() == 4);
    for (role, value) in [
        ("ocr", json!("minicpm-ocr")),
        ("metadata", json!("fixture-title")),
        ("embedding", json!({"model":"qwen3-embedding-4b"})),
        ("rerank", json!({"model":""})),
    ] {
        ensure!(roles.contains(&json!(role)));
        reject(app, json!({(role):value})).await?;
    }
    ensure!(app.json(PATH).await? == settings);
    Ok(())
}

async fn reindex(
    app: &Backend,
    runtime: &models::Runtime,
    body: Value,
    id: &str,
    dimensions: usize,
) -> Result<Value> {
    let calls = || runtime.embeddings.calls.lock().unwrap().len();
    let before = calls();
    let saved = save(app, &body).await?;
    let embedding = &saved["effective"]["embedding"];
    ensure!(embedding["model_id"] == id && embedding["dimensions"] == dimensions);
    // Each of the two documents has one distinct passage.
    until("model replacement", || Ok(calls() >= before + 2)).await?;
    app.wait(2, 10).await?;
    ensure!(calls() == before + 2);
    vectors(app, id, dimensions)?;
    Ok(saved)
}

pub async fn run(lib: &Library) -> Result<()> {
    let root = lib.root.join("model-settings");
    let runtime = models::start().await?;
    let env = [("LOOM_METADATA_API_KEY", "synthetic-title")];
    let app = Backend::configured(root.clone(), &runtime.url, &env).await?;
    let defaults = app.json(PATH).await?;
    let payload = defaults.to_string();
    ensure!(!payload.contains("synthetic-title") && !payload.contains(&runtime.url));
    insta::assert_json_snapshot!("defaults", defaults);

    save(&app, &json!({"metadata":"fixture-title"})).await?;
    let hotel = app.upload(lib.doc("hotel")).await?;
    app.wait(1, 10).await?;
    let detail = format!("/documents/{hotel}");
    ensure!(app.json(&detail).await?["title"] == "Fictional account summary");
    ensure!(runtime.metadata.calls.lock().unwrap().len() == 1);
    let overrides = json!({
        "metadata":"fixture-title",
        "embedding":{"model":"qwen3-embedding-0.6b","query_prefix":"find: "},
        "rerank":{"model":"","score":"logit"}
    });
    let saved = save(&app, &overrides).await?;
    ensure!(saved["effective"]["rerank"] == overrides["rerank"]);
    ensure!(save(&app, &overrides).await? == saved);
    // Include a valid change alongside an invalid one. Neither the live
    // settings nor the persisted copy may be partially updated.
    for bad in [
        json!([]),
        json!({"rerank":[""]}),
        json!({"embedding":["alias", 1024]}),
        json!({"api_key":"synthetic-key"}),
        json!({"embedding":{"model":"a","url":"http://127.0.0.1:0"}}),
        json!({"ocr":""}),
        json!({"metadata":null}),
        json!({"metadata":"  "}),
        json!({"ocr":"a\nb"}),
        json!({"metadata":"é".repeat(257)}),
        json!({"embedding":{}}),
        json!({"embedding":{"model":""}}),
        json!({"embedding":{"model":"a","identity":" "}}),
        json!({"metadata":"","embedding":{"model":"a","dimensions":0}}),
        json!({"embedding":{"model":"a","dimensions":65537}}),
        json!({"embedding":{"model":"a","query_prefix":"é".repeat(2049)}}),
        json!({"embedding":{"model":"a","passage_prefix":"é".repeat(2049)}}),
        json!({"rerank":{"score":"probability"}}),
        json!({"rerank":{"model":"","score":null}}),
        json!({"rerank":{"model":"a","score":"raw"}}),
    ] {
        reject(&app, bad).await?;
    }
    ensure!(app.json(PATH).await? == saved);
    let stored: String = app
        .db()?
        .query_row("SELECT overrides FROM model_settings", [], |r| r.get(0))?;
    ensure!(serde_json::from_str::<Value>(&stored)? == overrides);
    app.stop();
    let app = Backend::configured(root, &runtime.url, &env).await?;
    ensure!(app.json(PATH).await? == saved);
    app.wait(1, 10).await?;
    let calls = || runtime.embeddings.calls.lock().unwrap().len();
    ensure!(calls() == 1, "query-only changes must preserve the index");

    // Revert before the first 4B response. A subsequent upload waits for the
    // same worker to advance past the stale request, even if it was cancelled.
    let large = json!({"embedding":{"model":"qwen3-embedding-4b"}});
    let pending = runtime.embeddings.pause_next();
    save(&app, &large).await?;
    let mut release = tokio::time::timeout(Duration::from_secs(5), pending).await??;
    ensure!(app.json("/metrics").await?["pending_chunks"] == 1);
    vectors(&app, SMALL, 1024)?;
    ensure!(save(&app, &overrides).await? == saved);
    tokio::time::timeout(Duration::from_secs(3), release.closed()).await?;
    app.upload(lib.doc("march")).await?;
    app.wait(2, 10).await?;
    vectors(&app, SMALL, 1024)?;
    ensure!(calls() == 3, "rollback must reuse the original vector");
    let query = json!({"q":"Lodging", "semantic":true});
    ensure!(app.search(query.clone()).await?["total"] == 2);
    ensure!(runtime.reranks.calls.lock().unwrap().is_empty());
    ensure!(runtime
        .embeddings
        .calls
        .lock()
        .unwrap()
        .last()
        .is_some_and(|s| s == "find: lodging"));

    // Replace an unfinished migration while the same chunks still need
    // replacement. A late result for the old ID must leave both jobs intact.
    let pending = runtime.embeddings.pause_next();
    save(
        &app,
        &json!({"embedding":{"model":"qwen3-embedding-4b","identity":"discarded"}}),
    )
    .await?;
    let release = tokio::time::timeout(Duration::from_secs(5), pending).await??;
    let before = calls();
    let switched = save(&app, &large).await?;
    let _ = release.send(());
    app.wait(2, 10).await?;
    vectors(&app, LARGE, 2560)?;
    ensure!(calls() == before + 2);
    // Replacing the full set drops the disabled reranker and the title override.
    ensure!(switched["effective"]["metadata"] == "");
    ensure!(app.search(query).await?["total"] == 2);
    ensure!(runtime.reranks.calls.lock().unwrap().len() == 1);
    let prefixed = json!({"embedding":{
        "model":"qwen3-embedding-4b","identity":"revision-2","dimensions":2560,
        "passage_prefix":"doc: "
    }});
    let id = format!("revision-2/prefix-{:x}", Sha256::digest(b"doc: "));
    reindex(&app, &runtime, prefixed, &id, 2560).await?;
    ensure!(runtime
        .embeddings
        .calls
        .lock()
        .unwrap()
        .iter()
        .rev()
        .take(2)
        .all(|s| s.starts_with("doc: ")));
    ensure!(reindex(&app, &runtime, json!({}), SMALL, 1024).await? == defaults);
    ensure!(app.json(&detail).await?["title"] == "Fictional account summary");

    // A disabled worker must retain its jobs. A stale response with a
    // different score scale cannot consume them when matching resumes.
    save(&app, &json!({"rerank":{"model":""}})).await?;
    let travel = collections::save(&app, None, "Travel", "lodging").await?;
    ensure!(app.json("/collections").await?["collections"][0]["pending"] == 2);
    let before = runtime.reranks.calls.lock().unwrap().len();
    let pending = runtime.reranks.pause_next();
    save(
        &app,
        &json!({"rerank":{"model":"bge-reranker-v2-m3","score":"logit"}}),
    )
    .await?;
    let mut release = tokio::time::timeout(Duration::from_secs(5), pending).await??;
    save(&app, &json!({})).await?;
    tokio::time::timeout(Duration::from_secs(3), release.closed()).await?;
    collections::members(&app, travel, &[hotel]).await?;
    ensure!(runtime.reranks.calls.lock().unwrap().len() == before + 2);
    app.audit()?;
    println!("ok   persisted model settings, live provider changes, rollback and vector reuse");
    Ok(())
}
