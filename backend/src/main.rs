#![forbid(unsafe_code)]
#[cfg(all(
    feature = "test-fixtures",
    any(feature = "layout", not(debug_assertions))
))]
compile_error!("The isolated fixture backend requires a debug build without default features");
#[cfg(not(any(feature = "test-fixtures", feature = "layout")))]
compile_error!("Enable the layout feature for a production backend");

mod auth;
mod chunks;
mod collections;
mod compose;
mod documents;
mod download;
mod duplicates;
mod embeddings;
mod files;
mod images;
mod inference;
mod ingest;
mod media;
mod metadata;
mod metrics;
mod ocr;
mod ranking;
mod refresh;
mod scan;
mod server;
mod upload;
#[cfg(not(feature = "test-fixtures"))]
mod weights;
mod worker;
use anyhow::{ensure, Context, Result};
use axum::{
    extract::DefaultBodyLimit,
    http::StatusCode,
    response::{IntoResponse, Response},
    routing::{get, post},
    Json, Router,
};
use rusqlite::{params, Connection};
use serde_json::{json, Value};
use std::{
    collections::HashMap,
    path::PathBuf,
    sync::Arc,
    time::{Duration, Instant},
};
use tokio::{
    sync::{Notify, Semaphore},
    time::{timeout_at, Instant as Deadline},
};

#[derive(Clone)]
struct App {
    dir: PathBuf,
    models: inference::settings::Models,
    #[cfg(not(feature = "test-fixtures"))]
    ocr: ocr::Pipeline,
    wake: Arc<Notify>,
    render: Arc<Semaphore>,
    image_pages: images::Pages,
    image_cleanup: Arc<Notify>,
    file_wake: Arc<Notify>,
    collection_wake: Arc<Notify>,
    refresh_wake: Arc<Notify>,
    composition: Arc<tokio::sync::Mutex<()>>,
}
type Reply = Result<Response, Failure>;
struct Failure(StatusCode, String);
impl IntoResponse for Failure {
    fn into_response(self) -> Response {
        (self.0, Json(json!({"detail":self.1}))).into_response()
    }
}
impl From<anyhow::Error> for Failure {
    fn from(e: anyhow::Error) -> Self {
        eprintln!("{e:#}");
        Self(
            StatusCode::INTERNAL_SERVER_ERROR,
            "Document operation failed".into(),
        )
    }
}
impl From<rusqlite::Error> for Failure {
    fn from(error: rusqlite::Error) -> Self {
        Self::from(anyhow::Error::from(error))
    }
}
fn bad(msg: &str) -> Failure {
    Failure(StatusCode::BAD_REQUEST, msg.into())
}
fn missing() -> Failure {
    Failure(StatusCode::NOT_FOUND, "Document not found".into())
}

impl App {
    fn connect(&self) -> Result<Connection> {
        self.connect_with_timeout(Duration::from_secs(10))
    }
    fn connect_with_timeout(&self, busy: Duration) -> Result<Connection> {
        let c = Connection::open(self.dir.join("loom.sqlite"))?;
        c.busy_timeout(busy)?;
        c.pragma_update(None, "foreign_keys", true)?;
        c.pragma_update(None, "synchronous", "FULL")?;
        c.pragma_update(None, "fullfsync", true)?;
        ranking::register_cosine(&c)?;
        Ok(c)
    }
    async fn db<T: Send + 'static>(
        &self,
        f: impl FnOnce(&mut Connection) -> Result<T> + Send + 'static,
    ) -> Result<T> {
        let app = self.clone();
        tokio::task::spawn_blocking(move || f(&mut app.connect()?)).await?
    }
    // Request handlers can reject an operation with a specific HTTP status.
    // The worker and connection errors still use the normal database path.
    async fn request_db<T: Send + 'static>(
        &self,
        f: impl FnOnce(&mut Connection) -> Result<T, Failure> + Send + 'static,
    ) -> Result<T, Failure> {
        self.db(move |c| Ok(f(c))).await?
    }
    async fn read_db<T: Send + 'static>(
        &self,
        deadline: Option<Deadline>,
        f: impl FnOnce(&mut Connection) -> Result<T> + Send + 'static,
    ) -> Result<T, Failure> {
        use rusqlite::ErrorCode::{DatabaseBusy, DatabaseLocked, OperationInterrupted};
        let Some(deadline) = deadline else {
            return Ok(self.db(f).await?);
        };
        let expired = || {
            Failure(
                StatusCode::SERVICE_UNAVAILABLE,
                "Search timed out. Please retry.".into(),
            )
        };
        // Dropping spawn_blocking's handle cannot stop a running scan. Interrupt
        // SQLite on disconnect or expiry and bound lock waits between callbacks.
        let cancel = tokio_util::sync::CancellationToken::new();
        let _guard = cancel.clone().drop_guard();
        let app = self.clone();
        let read = tokio::task::spawn_blocking(move || {
            let stopped = move || cancel.is_cancelled() || Deadline::now() >= deadline;
            ensure!(!stopped(), "Search expired");
            let remaining = deadline.saturating_duration_since(Deadline::now());
            let mut c = app.connect_with_timeout(remaining.min(Duration::from_millis(150)))?;
            c.progress_handler(1_000, Some(stopped));
            f(&mut c)
        });
        let result = timeout_at(deadline, read)
            .await
            .map_err(|_| expired())?
            .context("search reader")?;
        if Deadline::now() >= deadline {
            return Err(expired());
        }
        result.map_err(|error| {
            match error
                .downcast_ref::<rusqlite::Error>()
                .and_then(rusqlite::Error::sqlite_error_code)
            {
                Some(DatabaseBusy | DatabaseLocked | OperationInterrupted) => expired(),
                _ => error.into(),
            }
        })
    }
    // Capture elapsed time before dispatching the write. Interactive searches
    // can return completed results even when the SQLite writer is busy.
    fn latency(
        &self,
        name: &'static str,
        start: Instant,
    ) -> impl std::future::Future<Output = ()> + 'static {
        let elapsed = start.elapsed().as_secs_f64() * 1000.;
        let app = self.clone();
        async move {
            if let Err(e) = app.db(move |c| metrics::record(c, name, elapsed)).await {
                eprintln!("Failed recording {name} latency: {e:#}");
            }
        }
    }
    async fn embed(
        &self,
        client: &inference::Client,
        text: &str,
        query: bool,
    ) -> Result<(String, Vec<u8>)> {
        let start = Instant::now();
        let res = client.embed(text, query).await?;
        if query && client.legacy_embedding() {
            // A search can be the first activity after the AI service changes.
            // Ask the indexer to verify the new identity before replacing vectors.
            if self
                .models
                .index()
                .as_ref()
                .is_none_or(|m| m.model_id != res.model_id || m.dimensions != res.embedding.len())
            {
                self.models.legacy_index(None);
                self.wake.notify_one();
            }
        }
        let sample = self.latency("embedding", start);
        if query {
            tokio::spawn(sample);
        } else {
            sample.await;
        }
        Ok((
            res.model_id,
            res.embedding
                .into_iter()
                .flat_map(f32::to_le_bytes)
                .collect(),
        ))
    }
}
fn init(c: &mut Connection, dir: &std::path::Path, source: Option<PathBuf>) -> Result<()> {
    chunks::migrate(c)?;
    embeddings::init(c)?;
    metrics::init(c)?;
    refresh::init(c)?;
    ingest::init(c)?;
    auth::init(c)?;
    upload::init(c, dir)?;
    files::schema(c, dir)?;
    collections::init(c)?;
    let Some(root) = source else { return Ok(()) };
    let root = root.canonicalize()?;
    let read = |name: &str| -> Result<Value> {
        Ok(serde_json::from_slice(&std::fs::read(root.join(name))?)?)
    };
    let meta = read("metadata.json")?;
    let tag_name = |id: &Value| -> Option<&str> {
        meta["tags"].as_array()?.iter().find(|v| v["id"] == *id)?["name"].as_str()
    };
    let files = read("raw_documents/index.json")?;
    let mut paths = HashMap::new();
    for file in files.as_array().context("file index")? {
        let path = root.join(file["path"].as_str().context("file path")?);
        let id = file["id"].as_i64().context("id")?;
        if c.prepare_cached("SELECT 1 FROM imported_documents WHERE source_path=?")?
            .exists([path.to_str().context("file path")?])?
        {
            paths.insert(id, path);
            continue;
        }
        let path = path.canonicalize()?;
        ensure!(
            path.starts_with(root.join("raw_documents"))
                && path.metadata()?.len() == file["bytes"].as_u64().context("size")?
        );
        paths.insert(id, path);
    }
    let tx = c.transaction()?;
    for d in read("documents.json")?.as_array().context("documents")? {
        if !d["deleted_at"].is_null() {
            continue;
        }
        let id = d["id"].as_i64().context("id")?;
        let path = paths.get(&id).context("original")?;
        let date = ["created_date", "created", "added"]
            .iter()
            .find_map(|k| d[*k].as_str())
            .unwrap_or("")
            .chars()
            .take(10)
            .collect::<String>();
        let tags = d["tags"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(tag_name)
            .collect::<Vec<_>>()
            .join(" ");
        let inserted = tx.execute(
            "INSERT INTO documents(title,date,pages,mime,path,content,tags,status)
             SELECT ?,?,?,?,?,?,?,'ready'
             WHERE NOT EXISTS (SELECT 1 FROM edited_documents WHERE original_path=?5)
               AND NOT EXISTS (SELECT 1 FROM imported_documents WHERE source_path=?5)
             ON CONFLICT(path) DO NOTHING",
            params![
                d["title"]
                    .as_str()
                    .filter(|s| !s.is_empty())
                    .or(d["original_file_name"].as_str())
                    .unwrap_or("Untitled"),
                date,
                d["page_count"].as_i64(),
                d["mime_type"].as_str().context("mime")?,
                path.to_str().context("path")?,
                d["content"].as_str().unwrap_or(""),
                tags
            ],
        )?;
        if inserted == 1 {
            let id = tx.last_insert_rowid();
            chunks::index_document(&tx, id)?;
            collections::queue_document(&tx, id)?;
        }
    }
    tx.commit()?;
    Ok(())
}

#[tokio::main]
async fn main() -> Result<()> {
    let dir = PathBuf::from(std::env::var("LOOM_DATA").unwrap_or_else(|_| ".loom".into()));
    let args: Vec<_> = std::env::args().skip(1).collect();
    if args.is_empty() {
        for folder in ["originals", "modified", "revisions"] {
            let folder = dir.join(folder);
            std::fs::create_dir_all(&folder)?;
            ensure!(
                std::fs::symlink_metadata(&folder)?.is_dir(),
                "Expected a library directory"
            );
        }
    } else {
        ensure!(
            dir.join("loom.sqlite").is_file(),
            "Specify an existing LOOM_DATA directory"
        );
    }
    let app = App {
        dir: dir.canonicalize()?,
        models: inference::settings::Models::from_env()?,
        #[cfg(not(feature = "test-fixtures"))]
        ocr: ocr::Pipeline::new(
            std::env::var_os("LOOM_MODELS").map_or_else(|| PathBuf::from("models"), PathBuf::from),
        ),
        wake: Default::default(),
        render: Arc::new(Semaphore::new(4)),
        image_pages: Default::default(),
        image_cleanup: Default::default(),
        file_wake: Default::default(),
        collection_wake: Default::default(),
        refresh_wake: Default::default(),
        composition: Default::default(),
    };
    #[cfg(feature = "test-fixtures")]
    if args.is_empty() || args[0] == "refresh" {
        ocr::fixtures::validate(&app.dir)?;
    }
    if !args.is_empty() {
        match args.as_slice() {
            [command, rest @ ..] if command == "device" => {
                return auth::command(&app.connect()?, rest);
            }
            [command, action] if command == "refresh" => {
                refresh::init(&app.connect()?)?;
                return refresh::bulk::run(&app, action).await;
            }
            [command, plan, crops, originals] if command == "import-images" => {
                let _lock = ingest::lock(&dir)?;
                let mut db = app.connect()?;
                refresh::init(&db)?;
                return images::import::attach(
                    &app.dir,
                    &mut db,
                    originals.as_ref(),
                    plan.as_ref(),
                    crops.as_ref(),
                );
            }
            _ => anyhow::bail!(
                "Usage: loom [device create <name> | device list | device revoke <id> | refresh --start|--resume|--retry | import-images PLAN CROPS ORIGINALS]"
            ),
        }
    }
    let _library_lock = ingest::lock(&dir)?;
    let listeners = server::Listeners::bind().await?;
    init(
        &mut app.connect()?,
        &app.dir,
        std::env::var_os("LOOM_IMPORT").map(PathBuf::from),
    )?;
    app.models.init(&mut app.connect()?)?;
    files::init(&mut app.connect()?, &app.dir)?;
    duplicates::init(&mut app.connect()?)?;
    let refresh_port = std::env::var("LOOM_REFRESH_PORT")
        .ok()
        .map(|value| value.parse::<std::num::NonZeroU16>())
        .transpose()
        .context("Invalid LOOM_REFRESH_PORT")?;
    let resume = std::env::var("LOOM_RESUME_REFRESH").is_ok_and(|v| v == "1");
    refresh::events::listen(app.clone(), resume, refresh_port)?;
    tokio::spawn(images::store::worker(app.clone()));
    tokio::spawn(files::worker(app.clone()));
    worker::start(app.clone());
    tokio::spawn(collections::worker(app.clone()));
    let api = Router::new()
        .merge(inference::settings::routes())
        .merge(collections::routes())
        .route("/metrics", get(metrics::get))
        .route("/metrics/search", post(metrics::search))
        .merge(documents::routes())
        .layer(DefaultBodyLimit::max(33 * 1024 * 1024))
        .with_state(app.clone());
    listeners.serve(app, api).await
}
