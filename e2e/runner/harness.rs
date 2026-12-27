use crate::{
    corpus::{self, Document},
    models,
};
use anyhow::{bail, ensure, Context, Result};
use reqwest::{
    multipart::{Form, Part},
    Client, RequestBuilder, StatusCode,
};
use rusqlite::{Connection, OpenFlags};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    env, fs,
    net::TcpListener,
    path::{Path, PathBuf},
    process::{Child, Command},
    time::{Duration, Instant},
};
use tokio::time::sleep;

pub const BINARY: &str = env!("CARGO_BIN_EXE_loom");
pub const API_PREFIX: &str = "/api/v1";

pub fn address() -> Result<String> {
    Ok(TcpListener::bind(("127.0.0.1", 0))?
        .local_addr()?
        .to_string())
}

pub fn isolated(binary: impl AsRef<std::ffi::OsStr>, root: &Path) -> Command {
    let mut cmd = Command::new(binary);
    for (key, _) in env::vars_os().filter(|(k, _)| k.to_string_lossy().starts_with("LOOM_")) {
        cmd.env_remove(key);
    }
    cmd.current_dir(root).env("LOOM_DATA", root).env(
        "LOOM_FIXTURE_DIR",
        env::var_os("LOOM_E2E_WORKER").expect("isolated harness"),
    );
    cmd
}

struct Process(Child);
impl Process {
    async fn start(cmd: &mut Command, readiness: &str, http: &Client) -> Result<Self> {
        let log = cmd.get_current_dir().unwrap().join("backend.log");
        let output = fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(&log)?;
        let mut process = Self(cmd.stderr(output).spawn()?);
        let deadline = Instant::now() + Duration::from_secs(20);
        loop {
            if process.0.try_wait()?.is_some() {
                bail!(
                    "backend exited during startup: {}",
                    fs::read_to_string(&log)?
                );
            }
            if http
                .get(readiness)
                .timeout(Duration::from_millis(500))
                .send()
                .await
                .is_ok_and(|r| r.status().is_success())
            {
                return Ok(process);
            }
            ensure!(Instant::now() < deadline, "backend startup timed out");
            sleep(Duration::from_millis(40)).await;
        }
    }
}

impl Drop for Process {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

pub struct Library {
    pub root: PathBuf,
    pub docs: Vec<Document>,
    pub ids: BTreeMap<String, i64>,
    pub backend: Backend,
    pub runtime: models::Runtime,
}

impl Library {
    async fn empty(root: &Path, directory: &str) -> Result<Self> {
        let docs = corpus::generate()?;
        let runtime = models::start().await?;
        let backend = Backend::start(root.join(directory), &runtime.url).await?;
        Ok(Self {
            root: root.to_owned(),
            docs,
            backend,
            ids: BTreeMap::new(),
            runtime,
        })
    }

    // Publish model replies and local picker inputs. Only the client under
    // test may populate this library, through the shared upload steps.
    pub async fn for_scenarios(root: &Path, directory: &str) -> Result<Self> {
        let lib = Self::empty(root, directory).await?;
        let uploads = root.join("uploads");
        fs::create_dir_all(&uploads)?;
        for file in corpus::files() {
            let alias = corpus::alias(file).context("unknown input file")?;
            fs::write(uploads.join(file), &lib.doc(alias).bytes)?;
        }
        let scan = corpus::rotated_scan(lib.doc("january"))?;
        ensure!(lib.docs.iter().all(|doc| doc.bytes != scan.bytes));
        fs::write(uploads.join(corpus::SCAN), &scan.bytes)?;
        lib.fixtures(&[(scan.key(), scan.record)])?;
        Ok(lib)
    }

    // HTTP-only goldens need an independent library with predictable metrics.
    pub async fn for_regressions(root: &Path) -> Result<Self> {
        let mut lib = Self::empty(root, "regressions").await?;
        lib.fixtures(&[])?;
        for doc in &lib.docs {
            lib.ids
                .insert(doc.name.clone(), lib.backend.upload(doc).await?);
        }
        lib.backend.wait(lib.docs.len(), 30).await?;
        Ok(lib)
    }

    pub fn fixtures(&self, extras: &[(String, Value)]) -> Result<()> {
        let mut records: BTreeMap<_, _> = self
            .docs
            .iter()
            .map(|d| (d.key(), d.record.clone()))
            .collect();
        records.extend(extras.iter().cloned());
        let tmp = self.root.join("fixtures.new");
        fs::write(&tmp, serde_json::to_vec(&records)?)?;
        fs::rename(tmp, self.root.join("fixtures.json"))?;
        Ok(())
    }

    // All three clients must leave the original library usable after their
    // temporary documents, copies and collections have been deleted.
    pub async fn verify_corpus(&self) -> Result<()> {
        self.backend.wait(self.docs.len(), 30).await?;
        let list = self.backend.json("/documents?limit=100").await?;
        let ids = list["documents"]
            .as_array()
            .context("document list")?
            .iter()
            .map(|d| d["id"].as_i64().context("document ID"))
            .collect::<Result<BTreeSet<_>>>()?;
        ensure!(
            ids == self.ids.values().copied().collect(),
            "changed corpus IDs"
        );
        ensure!(
            self.backend.json("/collections").await?["collections"] == serde_json::json!([]),
            "test collections left behind"
        );
        let db = self.backend.db()?;
        let mut pending = db.prepare(
            "SELECT 1 FROM pending_files
            UNION ALL SELECT 1 FROM pending_uploads
            UNION ALL SELECT 1 FROM pending_image_tasks
            UNION ALL SELECT 1 FROM ingest_jobs
            UNION ALL SELECT 1 FROM collection_jobs LIMIT 1",
        )?;
        until("storage cleanup", || Ok(!pending.exists([])?)).await?;
        self.backend.audit()?;
        for directory in ["originals", "modified"] {
            let count = fs::read_dir(self.backend.root.join(directory))?.count();
            ensure!(
                count == self.docs.len(),
                "unexpected {count} files in {directory}"
            );
        }
        for seed in &self.docs {
            let id = self.ids[&seed.name];
            let path = format!("/documents/{id}");
            let current = self.backend.json(&path).await?;
            ensure!(
                current["content"] == seed.record["markdown"],
                "changed OCR for {}",
                seed.name
            );
            let bytes = self
                .backend
                .get(&format!("{path}/file?variant=original"))
                .send()
                .await?
                .error_for_status()?
                .bytes()
                .await?;
            ensure!(bytes == seed.bytes, "changed original for {}", seed.name);
        }
        Ok(())
    }

    pub fn doc(&self, name: &str) -> &Document {
        self.docs.iter().find(|doc| doc.name == name).unwrap()
    }
}

pub struct Backend {
    pub root: PathBuf,
    pub url: String,
    pub http: Client,
    process: Process,
}

impl Backend {
    pub async fn start(root: PathBuf, inference: &str) -> Result<Self> {
        Self::configured(root, inference, &[]).await
    }

    pub async fn configured(
        root: PathBuf,
        inference: &str,
        settings: &[(&str, &str)],
    ) -> Result<Self> {
        Self::launch(root, Some(inference), settings, None).await
    }

    pub async fn legacy(root: PathBuf, url: &str, overrides: &[(&str, &str)]) -> Result<Self> {
        let mut settings = vec![("LOOM_AI_URL", url)];
        settings.extend_from_slice(overrides);
        Self::launch(root, None, &settings, None).await
    }

    pub async fn start_with_tls(root: &Path, inference: &str) -> Result<(Self, String)> {
        let bind = address()?;
        let app = Self::launch(root.into(), Some(inference), &[], Some(&bind)).await?;
        Ok((app, format!("https://{bind}{API_PREFIX}")))
    }

    async fn launch(
        root: PathBuf,
        inference: Option<&str>,
        settings: &[(&str, &str)],
        tls: Option<&str>,
    ) -> Result<Self> {
        fs::create_dir_all(&root)?;
        let bind = address()?;
        let url = format!("http://{bind}{API_PREFIX}");
        let http = Client::builder()
            .no_proxy()
            .timeout(Duration::from_secs(20))
            .build()?;
        let mut cmd = isolated(BINARY, &root);
        cmd.env("LOOM_BIND", bind);
        if let Some(url) = inference {
            cmd.env("LOOM_INFERENCE_URL", url);
        }
        if let Some(addr) = tls {
            cmd.env("LOOM_HTTPS_BIND", addr)
                .env("LOOM_TLS_CERT", root.join("cert.pem"))
                .env("LOOM_TLS_KEY", root.join("key.pem"));
        }
        // Only the generated export inside this disposable library is eligible.
        let export = root.join("synthetic-import");
        if export.is_dir() {
            cmd.env("LOOM_IMPORT", export);
        }
        cmd.envs(settings.iter().copied());
        let process = Process::start(&mut cmd, &format!("{url}/metrics"), &http).await?;
        Ok(Self {
            root,
            url,
            http,
            process,
        })
    }

    pub fn get(&self, path: &str) -> RequestBuilder {
        self.http.get(format!("{}{path}", self.url))
    }

    pub async fn json(&self, path: &str) -> Result<Value> {
        Ok(self
            .get(path)
            .send()
            .await?
            .error_for_status()?
            .json()
            .await?)
    }

    pub fn search_request(&self, body: Value) -> RequestBuilder {
        self.http
            .post(format!("{}/documents/search", self.url))
            .json(&body)
    }

    pub async fn search(&self, body: Value) -> Result<Value> {
        Ok(self
            .search_request(body)
            .send()
            .await?
            .error_for_status()?
            .json()
            .await?)
    }

    // A metadata-only change should invalidate a cached detail, even if
    // the PDF stayed the same. Use the independent list response as the
    // expected version before comparing the complete detail payload.
    pub async fn expect_detail_change(&self, expected: &mut Value) -> Result<()> {
        let id = expected["id"].as_i64().context("document id")?;
        let list = self.json(&format!("/documents?ids={id}")).await?;
        let summary = &list["documents"][0];
        ensure!(summary["id"] == id && summary["revision"] == expected["revision"]);
        let version = &summary["detail_revision"];
        ensure!(version.is_string() && version != &expected["detail_revision"]);
        expected["detail_revision"] = version.clone();
        Ok(())
    }

    pub async fn upload(&self, doc: &Document) -> Result<i64> {
        self.upload_detail(doc).await?["id"]
            .as_i64()
            .context("No document ID")
    }

    pub fn upload_request(&self, doc: &Document) -> RequestBuilder {
        let part = Part::bytes(doc.bytes.clone()).file_name(doc.name.clone());
        let form = Form::new()
            .part("file", part)
            .text("title", doc.title.clone());
        self.http
            .post(format!("{}/documents", self.url))
            .multipart(form)
    }

    pub async fn upload_detail(&self, doc: &Document) -> Result<Value> {
        let response = self.upload_request(doc).send().await?;
        ensure!(
            response.status() == StatusCode::CREATED,
            "upload {} failed: {}",
            doc.name,
            response.status()
        );
        Ok(response.json().await?)
    }

    pub async fn delete(&self, id: i64) -> Result<()> {
        let status = self
            .http
            .delete(format!("{}/documents/{id}", self.url))
            .send()
            .await?
            .status();
        ensure!(
            status == StatusCode::NO_CONTENT,
            "delete failed: {status}. {}",
            fs::read_to_string(self.root.join("backend.log"))?
        );
        Ok(())
    }

    pub async fn wait(&self, expected: usize, timeout: u64) -> Result<()> {
        let deadline = Instant::now() + Duration::from_secs(timeout);
        loop {
            let state = self.json("/documents?limit=100").await?;
            let docs = state["documents"]
                .as_array()
                .context("missing document list")?;
            if let Some(failed) = docs.iter().find(|d| d["status"] == "failed") {
                bail!("document {} failed processing", failed["id"]);
            }
            if docs.len() == expected
                && state["total"] == expected
                && state["indexed"] == expected
                && docs.iter().all(|d| d["status"] == "ready")
                && state["total_chunks"]
                    .as_u64()
                    .is_some_and(|n| n >= expected as u64)
                && state["total_chunks"] == state["indexed_chunks"]
                && self.json("/metrics").await?["pending_chunks"] == 0
            {
                return Ok(());
            }
            ensure!(
                Instant::now() < deadline,
                "processing timeout: {}/{} documents, {}/{} chunks indexed. {}",
                state["indexed"],
                expected,
                state["indexed_chunks"],
                state["total_chunks"],
                fs::read_to_string(self.root.join("backend.log"))?
            );
            sleep(Duration::from_millis(if timeout > 30 { 500 } else { 50 })).await;
        }
    }

    pub fn pid(&self) -> u32 {
        self.process.0.id()
    }

    pub fn stop(self) {
        drop(self.process);
    }

    pub fn db(&self) -> Result<Connection> {
        Ok(Connection::open_with_flags(
            self.root.join("loom.sqlite"),
            OpenFlags::SQLITE_OPEN_READ_ONLY,
        )?)
    }

    pub fn modified_file(&self, id: i64) -> Result<PathBuf> {
        let name: String = self.db()?.query_row(
            "SELECT name FROM modified_files WHERE document_id=?",
            [id],
            |row| row.get(0),
        )?;
        ensure!(
            !name.is_empty()
                && Path::new(&name)
                    .components()
                    .all(|part| matches!(part, std::path::Component::Normal(_))),
            "invalid modified file path for {id}"
        );
        Ok(self.root.join("modified").join(name))
    }

    pub async fn published_file(&self, id: i64) -> Result<PathBuf> {
        // The API can report a ready document before startup recovery has
        // republished its file. Wait for that document alone.
        let db = self.db()?;
        let mut pending = db.prepare("SELECT 1 FROM pending_files WHERE document_id=?")?;
        until("modified file publication", || Ok(!pending.exists([id])?)).await?;
        self.modified_file(id)
    }

    pub fn audit(&self) -> Result<()> {
        let db = self.db()?;
        let count = |table: &str| {
            db.query_row(&format!("SELECT count(*) FROM {table}"), [], |r| {
                r.get::<_, i64>(0)
            })
        };
        ensure!(
            count("pending_image_tasks")? == 0
                && count("ingest_jobs")? == 0
                && count("collection_jobs")? == 0,
            "unfinished tasks"
        );
        ensure!(
            count("pragma_foreign_key_check")? == 0,
            "invalid foreign keys"
        );
        ensure!(
            count("document_fingerprints")? == count("documents")?,
            "missing document fingerprints"
        );
        let hashes = db
            .prepare("SELECT DISTINCT sha256 FROM document_images")?
            .query_map([], |r| r.get::<_, String>(0))?
            .collect::<rusqlite::Result<BTreeSet<_>>>()?;
        let mut files = BTreeSet::new();
        let images = self.root.join("images");
        if images.exists() {
            for shard in fs::read_dir(images)? {
                let shard = shard?;
                for file in fs::read_dir(shard.path())? {
                    let path = file?.path();
                    let hash = format!("{:x}", Sha256::digest(fs::read(&path)?));
                    ensure!(
                        path == shard.path().join(format!("{hash}.png"))
                            && shard.file_name().as_encoded_bytes() == &hash.as_bytes()[..1],
                        "bad image path"
                    );
                    ensure!(files.insert(hash), "duplicate PNG");
                }
            }
        }
        ensure!(files == hashes, "orphan or missing PNG");
        Ok(())
    }
}

pub async fn until(label: &str, condition: impl FnMut() -> Result<bool>) -> Result<()> {
    until_within(label, Duration::from_secs(15), condition).await
}

pub async fn until_within(
    label: &str,
    timeout: Duration,
    mut condition: impl FnMut() -> Result<bool>,
) -> Result<()> {
    let deadline = Instant::now() + timeout;
    while !condition()? {
        ensure!(Instant::now() < deadline, "timeout waiting for {label}");
        sleep(Duration::from_millis(50)).await;
    }
    Ok(())
}
