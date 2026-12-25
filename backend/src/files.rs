//! The first file is immutable. Page edits give OCR a new input in
//! revisions/. The reader's downloadable output lives in modified/. It can
//! always be rebuilt from the current input and its page correction map.
mod archive;
mod names;
mod render;

use crate::{upload, App};
use anyhow::{ensure, Context, Result};
pub(super) use names::{filename, schema};
use rusqlite::{params, Connection, OptionalExtension, TransactionBehavior};
use std::{
    fs::{self, File},
    io::ErrorKind,
    os::unix::fs::symlink,
    path::{Path, PathBuf},
    sync::Mutex,
    time::Duration,
};

// The library lock allows just one writer process. Serialize file publication
// inside that process, including recovery and downloads after a crash. Never
// hold a SQLite transaction while rendering a PDF.
static PUBLICATION: Mutex<()> = Mutex::new(());

pub(super) fn suffix(mime: &str) -> &'static str {
    match mime {
        "application/pdf" => "pdf",
        "image/jpeg" => "jpg",
        "image/png" => "png",
        "image/heic" => "heic",
        "image/heif" => "heif",
        "text/csv" => "csv",
        _ => "bin",
    }
}

pub(super) fn corrected(map: Option<&str>) -> bool {
    map.is_some_and(|v| v != "[]")
}

fn output_mime<'a>(mime: &'a str, corrections: Option<&str>) -> &'a str {
    if corrected(corrections) && matches!(mime, "image/heif" | "image/heic") {
        "image/png"
    } else {
        mime
    }
}

fn link(dir: &Path, source: &Path) -> PathBuf {
    match source.strip_prefix(dir) {
        Ok(path) => Path::new("..").join(path),
        Err(_) => source.to_owned(),
    }
}

fn ready(dir: &Path, output: &Path, source: &Path, changed: bool) -> bool {
    if changed {
        output
            .symlink_metadata()
            .is_ok_and(|m| m.is_file() && m.len() != 0)
    } else {
        fs::read_link(output).is_ok_and(|p| p == link(dir, source))
    }
}

pub(super) fn init(c: &mut Connection, dir: &Path) -> Result<()> {
    archive::adopt(c, dir)?;
    migrate_edits(c, dir)?;
    // Seed existing libraries and repair missing outputs. Completed work
    // leaves no queue row, and a normal restart does not rewrite files.
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    {
        let mut query = tx.prepare(
            "SELECT id,path,page_corrections,edited_documents.document_id IS NOT NULL, m.name
             FROM documents LEFT JOIN edited_documents ON edited_documents.document_id=id
             LEFT JOIN modified_files m ON m.document_id=id
             WHERE NOT EXISTS(SELECT 1 FROM pending_files WHERE document_id=id)",
        )?;
        let mut rows = query.query([])?;
        while let Some(r) = rows.next()? {
            let id: i64 = r.get(0)?;
            let source = PathBuf::from(r.get::<_, String>(1)?);
            let map: Option<String> = r.get(2)?;
            let changed = r.get::<_, bool>(3)? || corrected(map.as_deref());
            let output = r
                .get::<_, Option<String>>(4)?
                .map(|n| names::path(dir, &n))
                .transpose()?;
            if output
                .as_ref()
                .is_none_or(|p| !ready(dir, p, &source, changed))
            {
                tx.execute("INSERT INTO pending_files(document_id) VALUES(?)", [id])?;
            }
        }
    }
    tx.commit()?;
    Ok(())
}

// Older versions mixed working PDFs with immutable uploads. Link first,
// move the database reference and reverse the reservation in one commit.
fn migrate_edits(c: &mut Connection, dir: &Path) -> Result<()> {
    let mut get = c.prepare(
        "SELECT id,path FROM documents d JOIN edited_documents e ON d.id=e.document_id
         WHERE path<>original_path",
    )?;
    let rows = get
        .query_map([], |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    drop(get);
    for (id, path) in rows {
        let old = Path::new(&path);
        if old.parent() != Some(dir.join("originals").as_path()) || !old.is_file() {
            continue;
        }
        let name = upload::managed_name(dir, old).context("Invalid legacy PDF name")?;
        let key = format!("revisions/{name}");
        let new = dir.join(&key);
        ensure!(new
            .symlink_metadata()
            .is_err_and(|e| e.kind() == ErrorKind::NotFound));
        c.execute("INSERT INTO pending_uploads(name) VALUES(?)", [&key])?;
        fs::hard_link(old, &new)?;
        File::open(dir.join("revisions"))?.sync_all()?;
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        ensure!(
            tx.execute(
                "UPDATE documents SET path=? WHERE id=? AND path=?",
                params![new.to_str().context("New revision")?, id, path]
            )? == 1
        );
        tx.execute(
            "UPDATE pending_uploads SET name=? WHERE name=?",
            [&name, &key],
        )?;
        tx.commit()?;
        upload::discard(c, dir, &name)?;
    }
    Ok(())
}

#[derive(PartialEq)]
struct Task {
    path: PathBuf,
    mime: Option<String>,
    corrections: Option<String>,
    edited: bool,
    retired_original: Option<PathBuf>,
    title: String,
    previous: Option<String>,
    previous_revision: Option<String>,
}

fn task(c: &Connection, id: i64) -> Result<Option<Task>> {
    Ok(c.query_row(
        "SELECT coalesce(d.path,p.retired_path),d.mime,d.page_corrections,
                e.document_id IS NOT NULL,p.retired_original,
                CASE WHEN d.title<>'' THEN d.title WHEN d.status='processing' THEN 'Processing document'
                     ELSE 'Untitled' END, m.name, m.revision
         FROM pending_files p LEFT JOIN documents d ON d.id=p.document_id
         LEFT JOIN edited_documents e ON e.document_id=d.id
         LEFT JOIN modified_files m ON m.document_id=d.id WHERE p.document_id=?",
        [id],
        |r| Ok(Task {
            path: PathBuf::from(r.get::<_, String>(0)?),
            mime: r.get(1)?,
            corrections: r.get(2)?,
            edited: r.get(3)?,
            retired_original: r.get::<_, Option<String>>(4)?.map(PathBuf::from),
            title: r.get(5)?,
            previous: r.get(6)?,
            previous_revision: r.get(7)?,
        })
    ).optional()?)
}

fn remove(path: &Path) -> Result<()> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == ErrorKind::NotFound => Ok(()),
        Err(e) => Err(e.into()),
    }
}

fn apply(c: &mut Connection, dir: &Path, id: i64) -> Result<()> {
    let _lock = PUBLICATION.lock().unwrap_or_else(|err| err.into_inner());
    while let Some(plan) = task(c, id)? {
        let folder = dir.join("modified");
        let temp = folder.join(format!(".{id}.tmp"));
        remove(&temp)?;
        let map = plan.corrections.as_deref();
        let revision = crate::compose::revision(plan.path.to_str().context("File path")?, map);
        let mut published = None;
        if let Some(mime) = plan.mime.as_deref() {
            if let Some(corrections) = map.filter(|_| corrected(map)) {
                // Renaming a previously corrected file (including migration
                // from ID-based paths) must not re-encode its contents.
                let previous = plan
                    .previous
                    .as_deref()
                    .filter(|_| plan.previous_revision.as_ref() == Some(&revision))
                    .map(|name| names::path(dir, name))
                    .transpose()?
                    .filter(|p| ready(dir, p, &plan.path, true));
                if let Some(previous) = previous {
                    fs::hard_link(previous, &temp)?;
                } else {
                    let file = File::create_new(&temp)?;
                    if let Err(e) = render::write(&plan.path, &temp, mime, corrections) {
                        remove(&temp)?;
                        return Err(e);
                    }
                    ensure!(file.metadata()?.len() > 0, "Empty modified file");
                    file.sync_all()?;
                }
            } else if plan.edited {
                fs::hard_link(&plan.path, &temp)?;
            } else {
                symlink(link(dir, &plan.path), &temp)?;
            }
            let base = names::filename(&plan.title, mime, output_mime(mime, map));
            published = Some(names::Target::reserve(c, dir, id, &base)?);
        }
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        if task(&tx, id)?.as_ref() != Some(&plan) {
            // An edit, rename, correction or delete won the race. The
            // reservation remains attached to the current pending task.
            remove(&temp)?;
            continue;
        }
        if !names::publish(&tx, dir, id, &temp, published.as_ref(), &revision)? {
            tx.commit()?;
            continue;
        }
        File::open(&folder)?.sync_all()?;
        if published.is_none() {
            upload::unlink(&tx, dir, &plan.path)?;
            if let Some(original) = &plan.retired_original {
                upload::unlink(&tx, dir, original)?;
            }
        }
        tx.execute("DELETE FROM pending_files WHERE document_id=?", [id])?;
        tx.commit()?;
    }
    Ok(())
}

fn process(c: &mut Connection, dir: &Path, ids: &[i64]) -> Result<()> {
    let mut failed = false;
    for &id in ids {
        if let Err(e) = apply(c, dir, id) {
            eprintln!("Document {id} file update deferred: {e:#}");
            failed = true;
        }
    }
    ensure!(!failed, "Document files pending");
    Ok(())
}

fn published(c: &Connection, dir: &Path, id: i64) -> Result<Option<PathBuf>> {
    c.query_row(
        "SELECT name FROM modified_files WHERE document_id=?",
        [id],
        |r| r.get::<_, String>(0),
    )
    .optional()?
    .map(|name| names::path(dir, &name))
    .transpose()
}

pub(super) async fn open_modified(
    app: &App,
    id: i64,
    source: String,
    mime: &str,
    map: Option<String>,
) -> Result<(tokio::fs::File, String), crate::Failure> {
    let dir = app.dir.clone();
    let mime = output_mime(mime, map.as_deref()).to_owned();
    let wake = app.file_wake.clone();
    let file = app
        .db(move |c| {
            use rustix::fs::{open, Mode, OFlags};
            let changed = corrected(map.as_deref())
                || c.prepare("SELECT 1 FROM edited_documents WHERE document_id=?")?
                    .exists([id])?;
            let mut output = published(c, &dir, id)?;
            if output
                .as_ref()
                .is_none_or(|file| !ready(&dir, file, Path::new(&source), changed))
            {
                // Never recreate a document removed since the first read.
                c.execute(
                    "INSERT INTO pending_files(document_id)
                 SELECT id FROM documents WHERE id=? AND path=? AND page_corrections IS ?
                 ON CONFLICT(document_id) DO NOTHING",
                    params![id, source, map],
                )?;
            }
            if c.prepare("SELECT 1 FROM pending_files WHERE document_id=?")?
                .exists([id])?
            {
                if let Err(e) = apply(c, &dir, id) {
                    wake.notify_one();
                    return Err(e);
                }
                output = published(c, &dir, id)?;
            }
            // Pin the inode before checking ownership and revision. A concurrent
            // rename must never serve a different document in a range request.
            let Some(output) = output else {
                return Ok(None);
            };
            let selected = if changed {
                output.as_path()
            } else {
                Path::new(&source)
            };
            let file = open(
                selected,
                OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NOFOLLOW | OFlags::NONBLOCK,
                Mode::empty(),
            )
            .map(File::from);
            let name = output
                .file_name()
                .and_then(|s| s.to_str())
                .context("Missing filename")?;
            let current = c
                .prepare(
                    "SELECT 1 FROM documents d JOIN modified_files m ON m.document_id=d.id
             WHERE d.id=?1 AND d.path=?2 AND d.page_corrections IS ?3 AND m.name=?4
               AND NOT EXISTS(SELECT 1 FROM pending_files WHERE document_id=?1)",
                )?
                .exists(params![id, source, map, name])?;
            if !current {
                return Ok(None);
            }
            let file = file?;
            ensure!(file.metadata()?.is_file(), "Expected a regular document");
            Ok(Some(file))
        })
        .await?
        .ok_or_else(crate::compose::stale)?;
    Ok((tokio::fs::File::from_std(file), mime))
}

// The database transaction has already committed. Filesystem failures
// leave durable work and never turn a successful merge into a failed one.
pub(super) async fn finish(app: &App, ids: &[i64]) {
    let ids = ids.to_owned();
    let dir = app.dir.clone();
    let _ = app.db(move |c| process(c, &dir, &ids)).await;
    // A released name can also unblock a different document's rename.
    app.file_wake.notify_one();
}

pub(super) async fn worker(app: App) {
    loop {
        let dir = app.dir.clone();
        let result = app
            .db(move |c| {
                let ids = c.prepare(
                "SELECT document_id FROM pending_files ORDER BY retired_path IS NULL,document_id"
            )?.query_map([],|r|r.get(0))?.collect::<rusqlite::Result<Vec<i64>>>()?;
                process(c, &dir, &ids)?;
                Ok(!ids.is_empty())
            })
            .await;
        match result {
            Ok(true) => continue,
            Ok(false) => app.file_wake.notified().await,
            Err(_) => crate::worker::wait_for(&app.file_wake, Some(Duration::from_secs(60))).await,
        }
    }
}
