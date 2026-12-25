//! A retry can arrive while the first request is writing its file, or after
//! the document was committed but the phone never received the response.
use crate::{
    auth::Principal,
    bad,
    documents::{one, one_with_duplicate},
    duplicates, files, ingest, media, App, Failure, Reply,
};
use anyhow::{ensure, Context, Result};
use axum::{
    body::Bytes,
    extract::{Multipart, State},
    http::{HeaderMap, HeaderValue, StatusCode},
    Extension,
};
use rusqlite::{params, Connection, OptionalExtension, TransactionBehavior};
use sha2::{Digest, Sha256};
use std::{fs, path::Path};
use tokio::io::AsyncWriteExt;
use uuid::Uuid;

pub fn init(c: &mut Connection, dir: &Path) -> Result<()> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    // Each device and retry key has its own receipt, even when they all
    // resolve to one file. Preserve tombstones from the one-to-one schema.
    let migrate = tx.table_exists(None, "upload_receipts")?
        && !tx.column_exists(None, "upload_receipts", "duplicate")?;
    if migrate {
        tx.execute_batch("ALTER TABLE upload_receipts RENAME TO old_upload_receipts")?;
    }
    tx.execute_batch(
        "CREATE TABLE IF NOT EXISTS upload_receipts (
            device_id INTEGER NOT NULL,
            key_hash BLOB NOT NULL CHECK(length(key_hash)=32),
            payload_hash BLOB NOT NULL CHECK(length(payload_hash)=32),
            document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
            duplicate INTEGER NOT NULL DEFAULT 0 CHECK(duplicate IN (0,1)),
            PRIMARY KEY(device_id,key_hash)
         ) WITHOUT ROWID;
         CREATE TABLE IF NOT EXISTS pending_uploads (name TEXT PRIMARY KEY NOT NULL);
         CREATE TABLE IF NOT EXISTS edited_documents (
            document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
            original_path TEXT NOT NULL UNIQUE
         );",
    )?;
    if migrate {
        tx.execute_batch(
            "INSERT INTO upload_receipts(device_id,key_hash,payload_hash,document_id)
             SELECT device_id,key_hash,payload_hash,document_id FROM old_upload_receipts;
             DROP TABLE old_upload_receipts;",
        )?;
    }
    tx.execute_batch(
        "CREATE INDEX IF NOT EXISTS receipts_document ON upload_receipts(document_id)",
    )?;
    tx.commit()?;
    // Startup holds the exclusive library lock. Only reap recorded reservations.
    let mut query = c.prepare("SELECT name FROM pending_uploads")?;
    let names = query
        .query_map([], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    drop(query);
    for name in names {
        discard(c, dir, &name)?;
    }
    Ok(())
}

fn generated_name(name: &str) -> bool {
    let Some((stem, "png" | "jpg" | "pdf" | "heic" | "heif" | "csv" | "bin")) =
        name.rsplit_once('.')
    else {
        return false;
    };
    Uuid::parse_str(stem).is_ok_and(|id| {
        id.get_version_num() == 4
            && id.get_variant() == uuid::Variant::RFC4122
            && id.to_string() == stem
    })
}

// Bare names retain the original pending_uploads format. A revision key
// always has exactly one fixed directory component.
pub(super) fn managed_name(dir: &Path, path: &Path) -> Option<String> {
    let name = path.file_name()?.to_str()?;
    if !generated_name(name) {
        return None;
    }
    if path == dir.join("originals").join(name) {
        Some(name.to_owned())
    } else if path == dir.join("revisions").join(name) {
        Some(format!("revisions/{name}"))
    } else {
        None
    }
}

pub(super) fn unlink(tx: &Connection, dir: &Path, path: &Path) -> Result<()> {
    if managed_name(dir, path).is_some()
        && !tx
            .prepare(
                "SELECT 1 FROM documents WHERE path=?1 UNION ALL
                      SELECT 1 FROM edited_documents WHERE original_path=?1",
            )?
            .exists([path.to_string_lossy().as_ref()])?
    {
        match fs::remove_file(path) {
            Ok(()) => {}
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Err(e) => return Err(e.into()),
        }
        #[cfg(unix)]
        fs::File::open(path.parent().context("Managed file directory")?)?.sync_all()?;
    }
    Ok(())
}

pub(super) fn discard(c: &mut Connection, dir: &Path, name: &str) -> Result<()> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    if tx.execute("DELETE FROM pending_uploads WHERE name=?", [name])? == 1 {
        let path = if name.starts_with("revisions/") {
            dir.join(name)
        } else {
            dir.join("originals").join(name)
        };
        if managed_name(dir, &path).as_deref() == Some(name) {
            unlink(&tx, dir, &path)?;
        }
    }
    tx.commit()?;
    Ok(())
}

#[derive(Clone, Copy)]
pub(super) struct Receipt {
    device: i64,
    key: [u8; 32],
    payload: [u8; 32],
}

pub(super) enum Outcome {
    Created(i64),
    Existing {
        id: i64,
        duplicate: bool,
        replayed: bool,
    },
    Conflict,
    Gone,
}

fn key(headers: &HeaderMap) -> Result<Option<[u8; 32]>, Failure> {
    let mut fields = headers.get_all("idempotency-key").iter();
    let Some(value) = fields.next() else {
        return Ok(None);
    };
    let bytes = value.as_bytes();
    if fields.next().is_some()
        || !(1..=128).contains(&bytes.len())
        || !bytes
            .iter()
            .all(|b| b.is_ascii_alphanumeric() || b"._~-".contains(b))
    {
        return Err(bad("Invalid Idempotency-Key"));
    }
    Ok(Some(Sha256::digest(bytes).into()))
}

impl Receipt {
    pub(super) fn merge(device: i64, headers: &HeaderMap, encoded: &[u8]) -> Result<Self, Failure> {
        Ok(Self {
            device,
            key: key(headers)?.ok_or_else(|| bad("Missing Idempotency-Key"))?,
            payload: Sha256::new()
                .chain_update(b"loom:merge:1\0")
                .chain_update(encoded)
                .finalize()
                .into(),
        })
    }

    pub(super) fn record(
        &self,
        tx: &rusqlite::Transaction,
        id: i64,
        duplicate: bool,
    ) -> Result<()> {
        tx.execute(
            "INSERT INTO upload_receipts(device_id,key_hash,payload_hash,document_id,duplicate)
             VALUES(?,?,?,?,?)",
            params![self.device, self.key, self.payload, id, duplicate],
        )?;
        Ok(())
    }

    pub(super) fn lookup(&self, c: &Connection) -> Result<Option<Outcome>> {
        Ok(c.query_row(
            "SELECT payload_hash=?1,document_id,duplicate FROM upload_receipts
             WHERE device_id=?2 AND key_hash=?3",
            params![self.payload, self.device, self.key],
            |row| {
                Ok(
                    match (row.get::<_, bool>(0)?, row.get::<_, Option<i64>>(1)?) {
                        (false, _) => Outcome::Conflict,
                        (true, None) => Outcome::Gone,
                        (true, Some(id)) => Outcome::Existing {
                            id,
                            duplicate: row.get(2)?,
                            replayed: true,
                        },
                    },
                )
            },
        )
        .optional()?)
    }
}

impl Outcome {
    pub(super) async fn respond(self, app: &App) -> Reply {
        let gone = || {
            Failure(
                StatusCode::GONE,
                "Uploaded document has been deleted".into(),
            )
        };
        match self {
            Self::Created(id) => {
                let mut response = one(app, id).await?;
                *response.status_mut() = StatusCode::CREATED;
                Ok(response)
            }
            Self::Existing {
                id,
                duplicate,
                replayed,
            } => {
                let mut response = one_with_duplicate(app, id, duplicate).await.map_err(|e| {
                    if e.0 == StatusCode::NOT_FOUND {
                        gone()
                    } else {
                        e
                    }
                })?;
                if replayed {
                    response
                        .headers_mut()
                        .insert("idempotency-replayed", HeaderValue::from_static("true"));
                }
                Ok(response)
            }
            Self::Conflict => Err(Failure(
                StatusCode::CONFLICT,
                "Idempotency-Key already used for another upload".into(),
            )),
            Self::Gone => Err(gone()),
        }
    }
}

fn existing(
    tx: &rusqlite::Transaction,
    receipt: Option<Receipt>,
    hash: &[u8; 32],
) -> Result<Option<Outcome>> {
    if let Some(r) = receipt {
        if let Some(prior) = r.lookup(tx)? {
            return Ok(Some(prior));
        }
    }
    let Some(id) = duplicates::find(tx, hash)? else {
        return Ok(None);
    };
    if let Some(r) = receipt {
        r.record(tx, id, true)?;
    }
    Ok(Some(Outcome::Existing {
        id,
        duplicate: true,
        replayed: false,
    }))
}

pub async fn upload(
    State(app): State<App>,
    Extension(Principal(device)): Extension<Principal>,
    headers: HeaderMap,
    mut form: Multipart,
) -> Reply {
    let key = key(&headers)?;
    let mut title = String::new();
    let mut data = None;
    while let Some(field) = form
        .next_field()
        .await
        .map_err(|_| bad("Invalid multipart upload"))?
    {
        match field.name() {
            Some("title") => {
                title = field
                    .text()
                    .await
                    .map_err(|_| bad("Invalid title"))?
                    .trim()
                    .to_owned()
            }
            Some("file") if data.is_none() => {
                data = Some(field.bytes().await.map_err(|_| bad("Cannot read file"))?)
            }
            _ => return Err(bad("Unexpected field")),
        }
    }
    if title.chars().count() > 240 {
        return Err(bad("Title too long"));
    }
    let bytes = data.ok_or_else(|| bad("Missing file"))?;
    if bytes.len() > 32 * 1024 * 1024 {
        return Err(Failure(
            StatusCode::PAYLOAD_TOO_LARGE,
            "Maximum upload is 32 MiB".into(),
        ));
    }
    // A replay does not write a file, revalidate the PDF or queue work. The
    // fingerprint excludes multipart boundaries, filenames and inferred titles.
    let content = bytes.clone();
    let label = title.clone();
    let (hash, receipt, prior) = app
        .db(move |c| {
            let hash = Sha256::digest(&content).into();
            let receipt = key.map(|key| {
                let payload = Sha256::new()
                    .chain_update((label.len() as u64).to_be_bytes())
                    .chain_update(label.as_bytes())
                    .chain_update(&content)
                    .finalize()
                    .into();
                Receipt {
                    device,
                    key,
                    payload,
                }
            });
            let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
            let prior = existing(&tx, receipt, &hash)?;
            tx.commit()?;
            Ok((hash, receipt, prior))
        })
        .await?;
    if let Some(outcome) = prior {
        return outcome.respond(&app).await;
    }
    let Some(mime) = media::scan_mime(&bytes) else {
        return Err(Failure(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "Expected PDF, JPEG or PNG".into(),
        ));
    };
    // After receiving a complete request, finish the write or its cleanup
    // even if the connection disappears while a filesystem operation runs.
    let outcome = tokio::spawn(store(app.clone(), title, bytes, mime, receipt, hash))
        .await
        .context("store upload")??;
    outcome.respond(&app).await
}

// Compositions and uploaded files share the same create-before-publish
// protocol. Startup also reaps any interrupted conversion intermediates.
pub(super) async fn reserve(
    app: &App,
    suffix: &str,
    revision: bool,
) -> Result<(String, std::path::PathBuf, tokio::fs::File)> {
    let folder = if revision { "revisions" } else { "originals" };
    let path = app
        .dir
        .join(folder)
        .join(format!("{}.{suffix}", Uuid::new_v4()));
    let name = managed_name(&app.dir, &path).context("Invalid file reservation")?;
    let pending = name.clone();
    let candidate = path.clone();
    app.db(move |c| {
        ensure!(!candidate.try_exists()?, "Original name already in use");
        c.execute("INSERT INTO pending_uploads(name) VALUES(?)", [pending])?;
        Ok(())
    })
    .await?;
    let original = match tokio::fs::File::create_new(&path).await {
        Ok(f) => f,
        Err(e) => {
            // No ownership of this path if exclusive creation failed.
            app.db(move |c| {
                c.execute("DELETE FROM pending_uploads WHERE name=?", [name])?;
                Ok(())
            })
            .await?;
            return Err(anyhow::Error::new(e).context("create original"));
        }
    };
    Ok((name, path, original))
}

pub(super) async fn sync(path: &Path, original: tokio::fs::File) -> Result<()> {
    // A write through a link in modified/ would otherwise mutate the
    // reader's input. Each new edit gets its own file reservation.
    let mut permissions = original.metadata().await?.permissions();
    permissions.set_readonly(true);
    original.set_permissions(permissions).await?;
    original.sync_all().await.context("sync original")?;
    drop(original);
    #[cfg(unix)]
    tokio::fs::File::open(path.parent().context("File directory")?)
        .await
        .context("open file directory")?
        .sync_all()
        .await
        .context("sync file directory")?;
    Ok(())
}

async fn store(
    app: App,
    title: String,
    bytes: Bytes,
    mime: &'static str,
    receipt: Option<Receipt>,
    hash: [u8; 32],
) -> Result<Outcome, Failure> {
    let (name, path, mut original) = reserve(&app, files::suffix(mime), false).await?;
    let result = async {
        original.write_all(&bytes).await.context("write original")?;
        sync(&path, original).await?;
        let pages = if mime == "application/pdf" {
            media::pdf_page_count(&path)
                .await?
                .filter(|&count| count <= 100)
                .ok_or_else(|| bad("Expected a readable PDF with 1–100 pages"))?
        } else {
            let (w, h) = image::image_dimensions(&path).map_err(|_| bad("Invalid image"))?;
            if w as u64 * h as u64 > 40000000 {
                return Err(bad("Maximum image size is 40 megapixels"));
            }
            1
        };
        let pending = name.clone();
        let wake = app.wake.clone();
        Ok(app
            .db(move |c| {
                // Concurrent requests may both pass the early lookup. Take the
                // writer lock before checking again and publish exactly one.
                let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
                if let Some(prior) = existing(&tx, receipt, &hash)? {
                    tx.commit()?;
                    return Ok(prior);
                }
                let id = ingest::enqueue(&tx, &title, pages, mime, &path.to_string_lossy())?;
                duplicates::set_file(&tx, id, Some(&hash))?;
                if let Some(r) = receipt {
                    r.record(&tx, id, false)?;
                }
                ensure!(tx.execute("DELETE FROM pending_uploads WHERE name=?", [pending])? == 1);
                tx.commit()?;
                wake.notify_one();
                Ok(Outcome::Created(id))
            })
            .await?)
    }
    .await;
    if let Ok(Outcome::Created(id)) = &result {
        files::finish(&app, &[*id]).await;
    } else {
        let dir = app.dir.clone();
        app.db(move |c| discard(c, &dir, &name)).await?;
    }
    result
}
