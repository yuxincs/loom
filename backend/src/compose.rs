//! PDF revisions are copy-on-write. A new file, OCR map, image ownership,
//! regenerated title and search passages become visible in a single commit.
mod pdf;

use crate::{
    auth::Principal,
    bad, chunks, collections,
    documents::one,
    duplicates,
    inference::settings::Models,
    metrics, missing,
    ocr::{PageCorrections, PageRanges},
    upload::{self, Outcome, Receipt},
    App, Failure, Reply,
};
use anyhow::{ensure, Context, Result};
use axum::{
    extract::{rejection::JsonRejection, Path, State},
    http::{HeaderMap, StatusCode},
    Extension, Json,
};
use rusqlite::{params, Connection, OptionalExtension, Transaction, TransactionBehavior};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    collections::{HashMap, HashSet},
    time::Instant,
};

// A view can change without touching the file. Include its correction map
// so cached thumbnails cannot get out of sync with the reader or editor.
pub(super) fn revision(path: &str, corrections: Option<&str>) -> String {
    let mut hash = Sha256::new().chain_update(path.as_bytes());
    if let Some(map) = corrections {
        hash.update(b"\0");
        hash.update(map.as_bytes());
    }
    format!("{:x}", hash.finalize())
}

pub(super) fn stale() -> Failure {
    Failure(
        StatusCode::CONFLICT,
        "A document has changed. Reopen it and try again.".into(),
    )
}

fn invalid(reason: &str) -> Failure {
    Failure(StatusCode::UNPROCESSABLE_ENTITY, reason.into())
}

#[derive(Deserialize, Serialize)]
struct SourceRef {
    id: i64,
    revision: String,
}

#[derive(Deserialize)]
pub(super) struct Edit {
    revision: String,
    pages: Vec<u32>,
}

#[derive(Deserialize)]
pub(super) struct Merge {
    sources: Vec<SourceRef>,
    // Older clients promised users their sources would be kept.
    #[serde(default)]
    delete_sources: bool,
}

enum Action {
    Edit(Vec<u32>),
    Merge(Receipt, bool),
}

pub(super) async fn edit(
    State(app): State<App>,
    Path(id): Path<i64>,
    body: Result<Json<Edit>, JsonRejection>,
) -> Reply {
    let Json(Edit { revision, pages }) =
        body.map_err(|_| bad("Expected a revision and page numbers"))?;
    if pages.is_empty()
        || pages.contains(&0)
        || pages.iter().collect::<HashSet<_>>().len() != pages.len()
    {
        return Err(bad("Keep at least one page and select each page only once"));
    }
    run(app, vec![SourceRef { id, revision }], Action::Edit(pages)).await
}

pub(super) async fn merge(
    State(app): State<App>,
    Extension(Principal(device)): Extension<Principal>,
    headers: HeaderMap,
    body: Result<Json<Merge>, JsonRejection>,
) -> Reply {
    let Json(Merge {
        sources,
        delete_sources,
    }) = body.map_err(|_| bad("Expected documents and their revisions"))?;
    if !(2..=100).contains(&sources.len())
        || sources.iter().map(|s| s.id).collect::<HashSet<_>>().len() != sources.len()
    {
        return Err(bad("Choose 2–100 distinct documents"));
    }
    // Preserve pre-upgrade retry receipts for non-destructive merges.
    let encoded = if delete_sources {
        serde_json::to_vec(&(&sources, true))
    } else {
        serde_json::to_vec(&sources)
    }
    .context("merge fingerprint")?;
    let receipt = Receipt::merge(device, &headers, &encoded)?;
    run(app, sources, Action::Merge(receipt, delete_sources)).await
}

struct Source {
    id: i64,
    path: String,
    mime: String,
    pages: u32,
    title: String,
    text: String,
    ranges: Option<String>,
    corrections: Option<String>,
}

fn read(c: &mut Connection, refs: Vec<SourceRef>) -> Result<Vec<Source>, Failure> {
    let tx = c.transaction()?;
    let mut sources = Vec::new();
    // A queued library backfill may be hours away. The published OCR is
    // usable now. Only an explicit Reprocess request reserves this revision.
    let mut get = tx.prepare(
        "SELECT path,mime,pages,title,content,page_ranges,page_corrections,status='ready' AND NOT EXISTS(
            SELECT 1 FROM ocr_refresh WHERE document_id=documents.id AND requested_at IS NOT NULL
                AND state IN ('pending','staged'))
         FROM documents WHERE id=?")?;
    for item in refs {
        let (source, ready) = get
            .query_row([item.id], |r| {
                Ok((
                    Source {
                        id: item.id,
                        path: r.get(0)?,
                        mime: r.get(1)?,
                        pages: r.get::<_, Option<u32>>(2)?.unwrap_or(0),
                        title: r.get(3)?,
                        text: r.get(4)?,
                        ranges: r.get(5)?,
                        corrections: r.get(6)?,
                    },
                    r.get::<_, bool>(7)?,
                ))
            })
            .optional()?
            .ok_or_else(missing)?;
        if !ready {
            return Err(Failure(
                StatusCode::CONFLICT,
                "Wait for text extraction to finish.".into(),
            ));
        }
        if revision(&source.path, source.corrections.as_deref()) != item.revision {
            return Err(stale());
        }
        if !matches!(
            source.mime.as_str(),
            "application/pdf" | "image/png" | "image/jpeg"
        ) {
            return Err(invalid("Only PDF, PNG and JPEG documents can be combined."));
        }
        sources.push(source);
    }
    Ok(sources)
}

struct Transcript {
    text: String,
    ranges: Option<String>,
    corrections: Option<String>,
    pages: u32,
}

impl Transcript {
    fn compose(sources: &[Source], action: &Action) -> Result<Self, Failure> {
        let mut text = String::new();
        let mut ranges = PageRanges::default();
        let mut corrections = PageCorrections::default();
        let mut pages = 0u32;
        let order = match action {
            Action::Edit(order) => Some(order.as_slice()),
            Action::Merge(..) => None,
        };
        for source in sources {
            let (body, map) =
                PageRanges::select(source.ranges.as_deref(), &source.text, source.pages, order)
                    .map_err(|_| invalid("The saved OCR page map is inconsistent."))?;
            ranges.append(&mut text, pages, &body, map);
            let source_map = PageCorrections::restore(source.corrections.as_deref(), source.pages)?;
            corrections.append(source_map, pages, order);
            pages = pages
                .checked_add(order.map_or(source.pages, |v| v.len() as u32))
                .context("Too many pages")?;
        }
        ranges.validate(&text, pages)?;
        let ranges = ranges.json()?;
        if matches!(action, Action::Edit(_)) && ranges.is_none() {
            return Err(invalid("This PDF has incomplete OCR page boundaries. Its pages cannot be safely separated."));
        }
        Ok(Self {
            text,
            ranges,
            corrections: corrections.json()?,
            pages,
        })
    }
}

async fn run(app: App, refs: Vec<SourceRef>, action: Action) -> Reply {
    if refs.iter().any(|s| s.id <= 0 || s.revision.is_empty()) {
        return Err(bad("Specify a document ID and file revision"));
    }
    // Once accepted, finish publication or cleanup even if the browser loses
    // the response. Serialize compositions only, never normal reads/uploads.
    tokio::spawn(async move {
        let _guard = app.composition.lock().await;
        if let Action::Merge(receipt, _) = &action {
            let key = *receipt;
            if let Some(outcome) = app.db(move |c| key.lookup(c)).await? {
                return outcome.respond(&app).await;
            }
        }
        let mut sources = app.request_db(move |c| read(c, refs)).await?;
        let originals = app.dir.join("originals");
        for source in &mut sources {
            let path = std::path::Path::new(&source.path);
            if !tokio::fs::try_exists(path)
                .await
                .context("Source document")?
            {
                return Err(missing());
            }
            // An imported page count may be stale. Checking only the
            // output length cannot detect a bad mapping after a removal.
            if source.mime == "application/pdf" {
                if source.pages == 0
                    || matches!(action, Action::Edit(_))
                    || path.parent() != Some(&originals)
                {
                    let physical = pdf::count(path).await?;
                    if source.pages != 0 && physical != source.pages {
                        return Err(invalid("The PDF page count differs from its OCR record."));
                    }
                    source.pages = physical;
                }
            } else {
                source.pages = 1;
            }
        }
        if let Action::Edit(order) = &action {
            let source = &sources[0];
            if source.mime != "application/pdf" {
                return Err(invalid("Only PDF pages can be edited."));
            }
            if order.iter().any(|&page| page > source.pages) {
                return Err(bad("A page number exceeds the document length"));
            }
            if order.iter().copied().eq(1..=source.pages) {
                return one(&app, source.id).await;
            }
        }
        let mut pending = Vec::new();
        let result = save(&app, sources, action, &mut pending).await;
        if !pending.is_empty() {
            let dir = app.dir.clone();
            let cleanup = app
                .db(move |c| {
                    for name in pending {
                        upload::discard(c, &dir, &name)?;
                    }
                    Ok(())
                })
                .await;
            if let Err(e) = cleanup {
                eprintln!("PDF file cleanup deferred to startup: {e:#}");
            }
        }
        match result? {
            Saved::Updated(id) => one(&app, id).await,
            Saved::Merge(outcome) => outcome.respond(&app).await,
            Saved::Stale => Err(stale()),
        }
    })
    .await
    .context("PDF composition task")?
}

enum Saved {
    Updated(i64),
    Merge(Outcome),
    Stale,
}

struct Replacement {
    name: String,
    path: String,
    hash: [u8; 32],
    transcript: Transcript,
    title: String,
    metadata_ms: f64,
}

async fn save(
    app: &App,
    sources: Vec<Source>,
    action: Action,
    pending: &mut Vec<String>,
) -> Result<Saved, Failure> {
    let transcript = Transcript::compose(&sources, &action)?;
    let (name, path) = pdf::build(app, &sources, &action, transcript.pages, pending).await?;
    let file = path.clone();
    let hash = tokio::task::spawn_blocking(move || duplicates::fingerprint(&file))
        .await
        .context("Fingerprint PDF")?
        .context("Read composed PDF")?;
    let started = Instant::now();
    let title = app
        .models
        .client()
        .title(&transcript.text)
        .await
        .map_err(|e| {
            eprintln!("PDF metadata generation failed: {e:#}");
            Failure(
                StatusCode::SERVICE_UNAVAILABLE,
                "Couldn’t generate a new title. Nothing was changed. Try again.".into(),
            )
        })?;
    let change = Replacement {
        name,
        hash,
        path: path.to_string_lossy().into_owned(),
        transcript,
        title,
        metadata_ms: started.elapsed().as_secs_f64() * 1000.,
    };
    let models = app.models.clone();
    let dir = app.dir.clone();
    let mut affected = Vec::new();
    if matches!(action, Action::Merge(_, true)) {
        affected.extend(sources.iter().map(|s| s.id));
    }
    let (saved, retired) = app
        .db(move |c| publish(c, &dir, &sources, action, change, &models))
        .await?;
    if let Some(name) = retired {
        pending.push(name);
    }
    if let Saved::Updated(id) | Saved::Merge(Outcome::Created(id)) = &saved {
        // The first reservation is the published PDF. Only intermediates
        // and a retired working copy can still need cleanup.
        pending.swap_remove(0);
        app.wake.notify_one();
        app.collection_wake.notify_one();
        app.image_cleanup.notify_one();
        // Release the selected names before naming the new PDF, which
        // can have the same title as a removed input.
        affected.push(*id);
        crate::files::finish(app, &affected).await;
    }
    Ok(saved)
}

fn publish(
    c: &mut Connection,
    dir: &std::path::Path,
    sources: &[Source],
    action: Action,
    replacement: Replacement,
    models: &Models,
) -> Result<(Saved, Option<String>)> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let delete_sources = matches!(action, Action::Merge(_, true));
    if let Action::Merge(receipt, _) = &action {
        if let Some(prior) = receipt.lookup(&tx)? {
            return Ok((Saved::Merge(prior), None));
        }
    }
    // No SQLite lock was held while assembling the file or asking AI for a
    // title. A deletion or a bulk refresh can have won that race.
    for source in sources {
        let matches = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM documents WHERE id=?1 AND path=?2 AND content=?3
                AND page_ranges IS ?4 AND page_corrections IS ?5 AND status='ready' AND NOT EXISTS(
                    SELECT 1 FROM ocr_refresh WHERE document_id=?1 AND requested_at IS NOT NULL
                        AND state IN ('pending','staged')))",
            params![
                source.id,
                source.path,
                source.text,
                source.ranges,
                source.corrections
            ],
            |row| row.get::<_, bool>(0),
        )?;
        if !matches {
            return Ok((Saved::Stale, None));
        }
    }
    let Replacement {
        name,
        path,
        hash,
        title,
        transcript,
        metadata_ms,
    } = replacement;
    let Transcript {
        text,
        ranges,
        corrections,
        pages,
    } = transcript;
    let mut retired = None;
    let (id, changed, result) = match action {
        Action::Edit(order) => {
            let old = &sources[0];
            let id = old.id;
            // Pin only the first original. Superseded working copies become
            // pending deletions in the same transaction as the path swap.
            let first = tx.execute(
                "INSERT INTO edited_documents(document_id,original_path) VALUES(?,?)
                 ON CONFLICT(document_id) DO NOTHING",
                params![id, old.path],
            )?;
            if first == 0 {
                let file = std::path::Path::new(&old.path);
                let name = upload::managed_name(dir, file).context("Invalid working copy")?;
                tx.execute("INSERT INTO pending_uploads(name) VALUES(?)", [&name])?;
                retired = Some(name);
            }
            tx.execute(
                "UPDATE documents SET path=?,title=?,content=?,page_ranges=?,page_corrections=?,pages=? WHERE id=?",
                params![path, title, text, ranges, corrections, pages, id],
            )?;
            tx.execute("DELETE FROM ocr_refresh WHERE document_id=?", [id])?;
            tx.execute(
                "DELETE FROM document_images WHERE document_id=? AND stage_page IS NOT NULL",
                [id],
            )?;
            move_images(&tx, id, &order)?;
            (
                id,
                title != old.title || text != old.text,
                Saved::Updated(id),
            )
        }
        Action::Merge(receipt, _) => {
            tx.execute(
                "INSERT INTO documents(path,title,content,page_ranges,page_corrections,pages,mime,status)
                 VALUES(?,?,?,?,?,?,'application/pdf','ready')",
                params![path, title, text, ranges, corrections, pages],
            )?;
            let id = tx.last_insert_rowid();
            let mut offset = 0;
            for source in sources {
                tx.execute(
                    "INSERT INTO document_images(document_id,src,geometry,sha256)
                     SELECT ?1,src,json_set(geometry,'$.page',json_extract(geometry,'$.page')+?2),sha256
                     FROM document_images WHERE document_id=?3 AND stage_page IS NULL
                     ORDER BY json_extract(geometry,'$.page'),id",
                    params![id,offset,source.id],
                )?;
                offset += source.pages;
            }
            receipt.record(&tx, id, false)?;
            (id, true, Saved::Merge(Outcome::Created(id)))
        }
    };
    duplicates::set_file(&tx, id, Some(&hash))?;
    duplicates::publish_text(&tx, id)?;
    if changed {
        chunks::replace_passages(&tx, id, models.index().as_ref())?;
        // Removed passages must disappear from vector search immediately.
        tx.execute("DELETE FROM previous_chunks WHERE document_id=?", [id])?;
        collections::queue_document(&tx, id)?;
    }
    metrics::record(&tx, "metadata", metadata_ms)?;
    // The new PDF is already durable. Copy image references and reuse
    // vectors above before cascading removal of the selected documents.
    if delete_sources {
        for source in sources {
            ensure!(tx.execute("DELETE FROM documents WHERE id=?", [source.id])? == 1);
        }
    }
    ensure!(tx.execute("DELETE FROM pending_uploads WHERE name=?", [name])? == 1);
    tx.commit()?;
    Ok((result, retired))
}

fn move_images(tx: &Transaction, id: i64, order: &[u32]) -> Result<()> {
    let dest: HashMap<_, _> = order
        .iter()
        .enumerate()
        .map(|(i, &page)| (page, i as u32 + 1))
        .collect();
    // Compute every move from the same original snapshot. Updating all
    // matching page numbers in a loop would move swapped figures twice.
    let images = tx
        .prepare(
            "SELECT id,json_extract(geometry,'$.page') FROM document_images
         WHERE document_id=? AND stage_page IS NULL",
        )?
        .query_map([id], |row| {
            Ok((row.get::<_, i64>(0)?, row.get::<_, u32>(1)?))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    for (image, page) in images {
        match dest.get(&page) {
            Some(&to) if to == page => (),
            Some(to) => {
                tx.execute(
                    "UPDATE document_images SET geometry=json_set(geometry,'$.page',?) WHERE id=?",
                    params![to, image],
                )?;
            }
            None => {
                tx.execute("DELETE FROM document_images WHERE id=?", [image])?;
            }
        }
    }
    Ok(())
}
