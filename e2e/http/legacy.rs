//! Compatibility is client-side only. This disposable mock covers old
//! installations still configured with LOOM_AI_URL during the transition.
use crate::{
    corpus,
    harness::{isolated, Backend, Library, BINARY},
};
use anyhow::{ensure, Result};
use axum::{
    extract::Multipart,
    http::{HeaderMap, StatusCode},
    response::{IntoResponse, Response},
    routing::{get, post},
    Json, Router,
};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::time::Duration;
use tokio::time::timeout;

const MODEL: &str = "legacy-fixture-v1";
type Reply = Result<Json<Value>, StatusCode>;

// The previous service streamed a JSON manifest followed by one MIME part
// for each distinct PNG, identified by the digest of its exact bytes.
fn illustrated_scan() -> Result<Response, StatusCode> {
    let png = corpus::stamp([0, 101, 81]).map_err(|_| StatusCode::INTERNAL_SERVER_ERROR)?;
    let hash = hex::encode(Sha256::digest(&png));
    let markdown = format!("Orchard\n\n![stamp]({})", corpus::STAMP);
    let manifest = json!({
        "title":"Orchard", "markdown":markdown, "metadata_ms":1.0,
        "page_ranges":[{"page":1,"start":0,"end":markdown.chars().count()}],
        "images":{(corpus::STAMP):{
            "page":1, "page_width":1200, "page_height":1600, "angle":0,
            "bbox":[0,0,120,80],"sha256":hash, "bytes":png.len()
        }}
    })
    .to_string();
    let mut body = format!(
        "--loom-test\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{manifest}\r\n\
         --loom-test\r\nContent-Type: image/png\r\nContent-Length: {}\r\nContent-ID: <{hash}>\r\n\r\n",
        manifest.len(), png.len()
    ).into_bytes();
    body.extend_from_slice(&png);
    body.extend_from_slice(b"\r\n--loom-test--\r\n");
    Ok((
        [("content-type", "multipart/mixed; boundary=loom-test")],
        body,
    )
        .into_response())
}

async fn ocr(headers: HeaderMap, mut data: Multipart) -> Result<Response, StatusCode> {
    if headers.get("accept").is_none_or(|v| v != "multipart/mixed") {
        return Err(StatusCode::NOT_ACCEPTABLE);
    }
    let file = data
        .next_field()
        .await
        .map_err(|_| StatusCode::BAD_REQUEST)?
        .filter(|f| f.name() == Some("file"))
        .ok_or(StatusCode::BAD_REQUEST)?;
    let bytes = file.bytes().await.map_err(|_| StatusCode::BAD_REQUEST)?;
    let (title, markdown, ranges) = if bytes.starts_with(b"%PDF-") {
        (
            "First sheet",
            "AAA\n\nBBB",
            json!([{"page":1,"start":0,"end":3},{"page":2,"start":5,"end":8}]),
        )
    } else if bytes.starts_with(b"\xff\xd8\xff") {
        ("Travel", "Lisbon", json!([{"page":1,"start":0,"end":6}]))
    } else if bytes.starts_with(b"\x89PNG") {
        return illustrated_scan();
    } else {
        return Err(StatusCode::UNSUPPORTED_MEDIA_TYPE);
    };
    Ok(Json(
        json!({"title":title,"markdown":markdown,"page_ranges":ranges,"images":{},"metadata_ms":1.0}),
    ).into_response())
}

async fn embed(Json(input): Json<Value>) -> Reply {
    if !input["query"].is_boolean() || !input["content"].is_string() {
        return Err(StatusCode::BAD_REQUEST);
    }
    Ok(Json(json!({"model_id":MODEL,"embedding":[1.0,0.0]})))
}

async fn rerank(Json(input): Json<Value>) -> Reply {
    let docs = input["documents"]
        .as_array()
        .filter(|v| v.len() == 2)
        .ok_or(StatusCode::BAD_REQUEST)?;
    if input["query"] != "lodging" || input.get("model").is_some() {
        return Err(StatusCode::BAD_REQUEST);
    }
    let first = docs
        .iter()
        .position(|d| d.as_str().is_some_and(|text| text.contains("Lisbon")))
        .ok_or(StatusCode::BAD_REQUEST)?;
    Ok(Json(
        json!({"model_id":"fixture-ranker","results":[{"index":first,"score":1.5},{"index":1-first,"score":-12.0}]}),
    ))
}

async fn title(Json(input): Json<Value>) -> Reply {
    if input["content"] != "BBB\n\nAAA" {
        return Err(StatusCode::BAD_REQUEST);
    }
    Ok(Json(json!({"title":"Reordered sheets"})))
}

pub async fn run(lib: &Library) -> Result<()> {
    let routes = Router::new()
        .route("/v1/ocr", post(ocr))
        .route(
            "/private-ocr-fixture/v1/ocr",
            post(|_: axum::body::Bytes| async {
                (StatusCode::SERVICE_UNAVAILABLE, "private-ocr-body")
            }),
        )
        .route(
            "/private-ocr-stream/v1/ocr",
            post(|_: axum::body::Bytes| async {
                // A truncated field can put its provider-supplied name in the parser error.
                (
                    [("content-type", "multipart/mixed; boundary=loom-test")],
                    "--loom-test\r\nContent-Disposition: form-data; name=\"private-ocr-field\"\r\n\
                     Content-Type: application/json\r\nContent-Length: 100\r\n\r\n{",
                )
            }),
        )
        .route("/v1/title", post(title))
        .route(
            "/v1/embeddings/model",
            get(|| async { Json(json!({"model_id":MODEL,"dimensions":2})) }),
        )
        .route("/v1/embeddings", post(embed))
        .route("/v1/rerank", post(rerank));
    let listener = tokio::net::TcpListener::bind(("127.0.0.1", 0)).await?;
    let url = format!("http://{}", listener.local_addr()?);
    let mut service = tokio::task::JoinSet::new();
    service.spawn(async move { axum::serve(listener, routes).await });
    let app = Backend::legacy(lib.root.join("compatibility"), &url, &[]).await?;
    super::settings::legacy(&app).await?;
    let ledger = app.upload(lib.doc("ledger")).await?;
    let hotel = app.upload(lib.doc("hotel")).await?;
    app.wait(2, 10).await?;
    let search = app.search(json!({"q":"lodging", "semantic":true})).await?;
    // Both documents have the same vector. Only matching the old score
    // format can place the second upload first.
    ensure!(search["total"] == 2 && search["documents"][0]["id"] == hotel);
    let first = app.json(&format!("/documents/{ledger}")).await?;
    ensure!(first["title"] == "First sheet" && first["content"] == "AAA\n\nBBB");
    let edited = app
        .http
        .put(format!("{}/documents/{ledger}/pages", app.url))
        .json(&json!({"revision":first["revision"],"pages":[2,1]}))
        .send()
        .await?
        .error_for_status()?
        .json::<Value>()
        .await?;
    ensure!(edited["title"] == "Reordered sheets" && edited["content"] == "BBB\n\nAAA");
    app.wait(2, 10).await?;
    let jan = app.upload(lib.doc("january")).await?;
    app.wait(3, 10).await?;
    let record = app.json(&format!("/documents/{jan}")).await?;
    let image = &record["images"][0]["id"];
    ensure!(image.is_i64());
    let bytes = app
        .get(&format!("/documents/{jan}/images/{image}"))
        .send()
        .await?
        .error_for_status()?
        .bytes()
        .await?;
    ensure!(bytes.as_ref() == corpus::stamp([0, 101, 81])?.as_slice());
    app.audit()?;
    let root = app.root.clone();
    app.stop();

    // Exercise the CLI's full error chain and resume the same pending work.
    for (path, action, detail) in [
        ("private-ocr-fixture", "--start", "503"),
        ("private-ocr-stream", "--resume", "decode"),
    ] {
        let output = timeout(
            Duration::from_secs(10),
            tokio::process::Command::from(isolated(BINARY, &root))
                .env("LOOM_AI_URL", format!("{url}/{path}"))
                .args(["refresh", action])
                .kill_on_drop(true)
                .output(),
        )
        .await??;
        let error = String::from_utf8(output.stderr)?;
        ensure!(!output.status.success() && error.contains("--resume") && error.contains(detail));
        ensure!(
            !error.contains(&url) && !error.contains("private-ocr-"),
            "legacy OCR endpoint or response body leaked in CLI diagnostics"
        );
    }

    // Move only titles and embeddings to a standard endpoint. Its embedding
    // role accepts no credentials, so forwarding the legacy key would fail.
    let provider = crate::models::start().await?;
    let root = lib.root.join("mixed");
    let settings = [
        ("LOOM_INFERENCE_API_KEY", "synthetic-legacy"),
        ("LOOM_EMBEDDING_URL", provider.url.as_str()),
        ("LOOM_METADATA_URL", provider.url.as_str()),
        ("LOOM_METADATA_MODEL", "fixture-title"),
        ("LOOM_METADATA_API_KEY", "synthetic-title"),
    ];
    let paused = provider.metadata.pause_next();
    let app = Backend::legacy(root.clone(), &url, &settings).await?;
    let id = app.upload(lib.doc("hotel")).await?;
    let mut request = timeout(Duration::from_secs(5), paused).await??;
    app.stop();
    timeout(Duration::from_secs(3), request.closed()).await?;
    // Remove the old listener entirely. Recovery must use saved OCR, even
    // though the interrupted metadata request will need a second attempt.
    service.shutdown().await;
    let app = Backend::legacy(root, &url, &settings).await?;
    app.wait(1, 10).await?;
    let doc = app.json(&format!("/documents/{id}")).await?;
    ensure!(doc["title"] == "Fictional account summary" && doc["content"] == "Lisbon");
    ensure!(provider.metadata.calls.lock().unwrap().len() == 2);
    ensure!(provider.embeddings.calls.lock().unwrap().len() == 1);
    app.audit()?;
    println!("ok   legacy provider, mixed roles, credential isolation and title recovery without repeated OCR");
    Ok(())
}
