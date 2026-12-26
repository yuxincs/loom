//! Isolated llama-server wire fixtures and deterministic controls for the backend.
use crate::http::recognition;
use anyhow::{ensure, Context, Result};
use axum::{
    extract::State,
    http::{HeaderMap, StatusCode},
    routing::post,
    Json, Router,
};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc, Mutex,
    },
    time::Duration,
};
use tokio::sync::{mpsc, oneshot};

fn terms(text: &str) -> BTreeMap<String, f32> {
    let text = text
        .split_once("\nQuery: ")
        .map_or(text, |(_, query)| query);
    text.to_lowercase()
        .split(|ch: char| !ch.is_alphanumeric())
        .filter(|word| !word.is_empty())
        .map(|word| {
            let (key, weight) = match word {
                "electricity" => ("power", 1.0),
                "bike" => ("bicycle", 1.0),
                "lodging" => ("hotel", 1.0),
                "a" | "an" | "and" | "at" | "for" | "in" | "is" | "my" | "of" | "on" | "the"
                | "to" => (word, 0.1),
                _ => (word, 1.0),
            };
            (key.to_owned(), weight)
        })
        .collect()
}

// The test receives a release handle when a request reaches the fixture.
// Dropping a client request should close the handle at the matching endpoint.
pub type Release = oneshot::Sender<()>;

#[derive(Clone, Default)]
pub struct Model<T> {
    pub calls: Arc<Mutex<Vec<T>>>,
    pub fail: Arc<AtomicBool>,
    pub malformed: Arc<AtomicBool>,
    pub wrong_model: Arc<AtomicBool>,
    gate: Arc<Mutex<Option<oneshot::Sender<Release>>>>,
}

impl<T> Model<T> {
    pub fn pause_next(&self) -> oneshot::Receiver<Release> {
        let (ready, arrived) = oneshot::channel();
        *self.gate.lock().unwrap() = Some(ready);
        arrived
    }

    async fn record(&self, input: T) -> Result<(), StatusCode> {
        self.calls.lock().unwrap().push(input);
        let gate = self.gate.lock().unwrap().take();
        if let Some(ready) = gate {
            let (release, wait) = oneshot::channel();
            let _ = ready.send(release);
            let _ = wait.await;
        }
        if self.fail.load(Ordering::SeqCst) {
            return Err(StatusCode::SERVICE_UNAVAILABLE);
        }
        Ok(())
    }
}

type Reply = Result<Json<Value>, StatusCode>;

// Custom model aliases require their own fake credentials. A key meant
// for another role or sent to the default listener must never be accepted.
fn authorize(
    body: &Value,
    headers: &HeaderMap,
    default: &str,
    role: &str,
) -> Result<(), StatusCode> {
    let token = headers.get("authorization");
    if (body["model"] == default && token.is_none())
        || (body["model"] == format!("fixture-{role}")
            && token.is_some_and(|h| *h == format!("Bearer synthetic-{role}")))
    {
        return Ok(());
    }
    Err(StatusCode::UNAUTHORIZED)
}

pub const PREFIX: &str =
    "Instruct: Given a search query, retrieve relevant documents that answer the query\nQuery: ";

fn web_client() -> bool {
    std::env::var("LOOM_E2E_CLIENT").as_deref() == Ok("web")
}

// Only the web worker creates these gates. The browser can observe a real
// job in progress without guessing the provider latency or mocking Core.
async fn gate(name: &str) -> Result<(), StatusCode> {
    if !web_client() {
        return Ok(());
    }
    let root = std::env::var_os("LOOM_E2E_WORKER").expect("isolated harness");
    let path = std::path::PathBuf::from(root).join(format!("hold-{name}"));
    let deadline = tokio::time::Instant::now() + Duration::from_secs(60);
    while path.exists() {
        if tokio::time::Instant::now() >= deadline {
            return Err(StatusCode::REQUEST_TIMEOUT);
        }
        tokio::time::sleep(Duration::from_millis(25)).await;
    }
    Ok(())
}

async fn embed(
    State(model): State<Model<String>>,
    headers: HeaderMap,
    Json(body): Json<Value>,
) -> Reply {
    let alias = if body["model"] == "qwen3-embedding-4b" {
        "qwen3-embedding-4b"
    } else {
        "qwen3-embedding-0.6b"
    };
    authorize(&body, &headers, alias, "embedding")?;
    let input = body["input"]
        .as_str()
        .filter(|s| !s.trim().is_empty())
        .ok_or(StatusCode::BAD_REQUEST)?;
    if body["encoding_format"] != "float" {
        return Err(StatusCode::BAD_REQUEST);
    }
    gate("embedding").await?;
    model.record(input.to_owned()).await?;
    // The authenticated custom fixture retains the old model's width.
    let width = if body["model"] == "qwen3-embedding-0.6b" {
        1024
    } else {
        2560
    };
    let mut vector = vec![0.0; width];
    for (word, weight) in terms(input) {
        let digest = Sha256::digest(word.as_bytes());
        let bucket = u32::from_be_bytes(digest[..4].try_into().unwrap()) as usize % vector.len();
        vector[bucket] += weight;
    }
    if vector.iter().all(|&n| n == 0.0) {
        vector[0] = 1.0;
    }
    if model.malformed.load(Ordering::SeqCst) {
        vector.pop();
    }
    let alias = if model.wrong_model.load(Ordering::SeqCst) {
        json!("unrequested-checkpoint")
    } else {
        body["model"].clone()
    };
    Ok(Json(
        json!({"object":"list","model":alias,"data":[{"object":"embedding","index":0,"embedding":vector}]}),
    ))
}

async fn score(
    State(model): State<Model<Value>>,
    headers: HeaderMap,
    Json(body): Json<Value>,
) -> Reply {
    authorize(&body, &headers, "bge-reranker-v2-m3", "rerank")?;
    let query = terms(body["query"].as_str().ok_or(StatusCode::BAD_REQUEST)?);
    let docs = body["documents"]
        .as_array()
        .filter(|v| !v.is_empty() && v.len() <= 10)
        .ok_or(StatusCode::BAD_REQUEST)?;
    gate("matching").await?;
    model.record(body.clone()).await?;
    let mut results = Vec::new();
    for (index, doc) in docs.iter().enumerate() {
        let words = terms(doc.as_str().ok_or(StatusCode::BAD_REQUEST)?);
        let overlap = words.keys().filter_map(|word| query.get(word)).sum::<f32>();
        // llama-server returns probabilities sorted by score. The backend
        // must restore input order before combining them with search hits.
        let probability = 1.0 / (1.0 + (6.0 - 4.0 * overlap).exp());
        results.push(json!({"index":index,"relevance_score":probability}));
    }
    results.sort_by(|a, b| {
        b["relevance_score"]
            .as_f64()
            .unwrap()
            .total_cmp(&a["relevance_score"].as_f64().unwrap())
    });
    if model.malformed.load(Ordering::SeqCst) {
        results[0]["index"] = if results.len() > 1 {
            results[1]["index"].clone()
        } else {
            json!(1)
        };
    }
    Ok(Json(json!({"model":body["model"],"results":results})))
}

async fn chat(
    State((metadata, ocr)): State<(Model<Value>, recognition::Script)>,
    headers: HeaderMap,
    Json(body): Json<Value>,
) -> Reply {
    match body["model"].as_str() {
        Some("fixture-unavailable") => Err(StatusCode::SERVICE_UNAVAILABLE),
        Some("fixture-title") => {
            authorize(&body, &headers, "", "title")?;
            if body["response_format"]["type"] != "json_schema"
                || body["messages"][0]["role"] != "system"
                || body["messages"][1]["role"] != "user"
                || !body["messages"][1]["content"].is_string()
            {
                return Err(StatusCode::BAD_REQUEST);
            }
            metadata.record(body).await?;
            let text = json!({"title":"Fictional account summary"}).to_string();
            Ok(Json(
                json!({"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":text}}]}),
            ))
        }
        _ => {
            authorize(&body, &headers, "minicpm-ocr", "ocr")?;
            ocr.respond(&body).await
        }
    }
}

// A paused fixture reports its backend or refresh CLI process ID, so the
// tests can verify that the work stays with the process which owns it.
type OcrPause = (u32, Release);

async fn pause_ocr(
    State(pauses): State<mpsc::Sender<OcrPause>>,
    Json((pid, _thread)): Json<(u32, String)>,
) -> Result<Json<()>, StatusCode> {
    if web_client() {
        gate("ocr").await?;
        return Ok(Json(()));
    }
    let (release, wait) = oneshot::channel();
    pauses
        .send((pid, release))
        .await
        .map_err(|_| StatusCode::SERVICE_UNAVAILABLE)?;
    wait.await.map_err(|_| StatusCode::SERVICE_UNAVAILABLE)?;
    Ok(Json(()))
}

pub struct Runtime {
    pub url: String,
    pub embeddings: Model<String>,
    pub reranks: Model<Value>,
    pub metadata: Model<Value>,
    pub ocr: recognition::Script,
    paused: tokio::sync::Mutex<mpsc::Receiver<OcrPause>>,
    server: tokio::task::JoinHandle<()>,
}

impl Runtime {
    pub async fn next_ocr(&self) -> Result<OcrPause> {
        let (pid, release) =
            tokio::time::timeout(Duration::from_secs(15), self.paused.lock().await.recv())
                .await
                .context("OCR did not start")?
                .context("OCR control closed")?;
        ensure!(!release.is_closed(), "OCR ended before release");
        Ok((pid, release))
    }

    pub async fn blocked_ocr(&self, expected: u32) -> Result<Release> {
        let (pid, release) = self.next_ocr().await?;
        ensure!(pid == expected, "OCR ran outside the invoking backend");
        Ok(release)
    }
}

impl Drop for Runtime {
    fn drop(&mut self) {
        self.server.abort();
    }
}

pub async fn start() -> Result<Runtime> {
    let embeddings: Model<String> = Default::default();
    let reranks: Model<Value> = Default::default();
    let metadata: Model<Value> = Default::default();
    let ocr = recognition::Script::default();
    let (pauses, paused) = mpsc::channel(1);
    let routes = Router::new()
        .route("/v1/embeddings", post(embed).with_state(embeddings.clone()))
        .route("/v1/rerank", post(score).with_state(reranks.clone()))
        .route(
            "/v1/chat/completions",
            post(chat).with_state((metadata.clone(), ocr.clone())),
        )
        .route("/pause-ocr", post(pause_ocr).with_state(pauses));
    let listener = tokio::net::TcpListener::bind(("127.0.0.1", 0)).await?;
    let url = format!("http://{}/v1", listener.local_addr()?);
    let server = tokio::spawn(async move { axum::serve(listener, routes).await.unwrap() });
    Ok(Runtime {
        url,
        embeddings,
        reranks,
        metadata,
        ocr,
        paused: tokio::sync::Mutex::new(paused),
        server,
    })
}
