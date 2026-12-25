//! Serial, restartable bulk OCR. The command and optional supervisor share
//! a lock. The HTTP service can keep serving the old document throughout.
use super::source::{self, Source};
use crate::{
    images,
    inference::{Client, ProviderError},
    ocr, App,
};
use anyhow::{ensure, Context, Result};
use rusqlite::{params, Connection, OptionalExtension, TransactionBehavior};
use std::{fs::File, path::PathBuf, time::Instant};

// Older checkpoints do not preserve page boundaries. Restart that PDF
// instead of combining an unmapped prefix with a mapped suffix.
const VERSION: i64 = 6;

struct Job {
    id: i64,
    path: PathBuf,
    mime: String,
}

fn next(c: &mut Connection, requested_only: bool) -> Result<Option<Job>> {
    Ok(c.query_row(
        "SELECT id,path,mime FROM documents JOIN ocr_refresh ON id=document_id
         WHERE state='pending' AND (status='ready' OR (status='failed' AND requested_at IS NOT NULL))
           AND (NOT ?1 OR requested_at IS NOT NULL)
         ORDER BY requested_at IS NULL, requested_at, id LIMIT 1",
        [requested_only],
        |r| {
            Ok(Job {
                id: r.get(0)?,
                path: PathBuf::from(r.get::<_, String>(1)?),
                mime: r.get(2)?,
            })
        },
    )
    .optional()?)
}

fn pending(c: &Connection, id: i64) -> Result<bool> {
    Ok(c.query_row(
        "SELECT EXISTS(SELECT 1 FROM ocr_refresh WHERE document_id=? AND state='pending')",
        [id],
        |r| r.get(0),
    )?)
}

pub(super) fn discard(c: &Connection, id: i64) -> Result<()> {
    c.execute("DELETE FROM ocr_refresh_parts WHERE document_id=?", [id])?;
    c.execute(
        "DELETE FROM document_images WHERE document_id=? AND stage_page IS NOT NULL",
        [id],
    )?;
    Ok(())
}

fn prepare(c: &mut Connection, action: &str) -> Result<()> {
    match action {
        "--resume" => return Ok(()),
        "--start" | "--retry" => (),
        _ => anyhow::bail!("Expected --start, --resume or --retry"),
    }
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    if action == "--start" {
        ensure!(
            !tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM ocr_refresh WHERE state IN ('pending','staged'))",
                [],
                |r| r.get::<_, bool>(0)
            )?,
            "Refresh in progress, use --resume"
        );
        tx.execute(
            "DELETE FROM document_images WHERE stage_page IS NOT NULL",
            [],
        )?;
        tx.execute("DELETE FROM ocr_refresh", [])?;
        tx.execute(
            "INSERT INTO ocr_refresh(document_id) SELECT id FROM documents WHERE status='ready'",
            [],
        )?;
    } else {
        tx.execute(
            "UPDATE ocr_refresh SET state='pending',error=NULL WHERE state='failed'",
            [],
        )?;
    }
    tx.commit()?;
    Ok(())
}

#[derive(Default)]
struct Transcript {
    markdown: String,
    suggested_title: Option<String>,
    page_ranges: ocr::PageRanges,
    page_corrections: ocr::PageCorrections,
    pages: u32,
    ocr_ms: f64,
    metadata_ms: f64,
}
impl Transcript {
    fn add(
        &mut self,
        text: &str,
        ranges: ocr::PageRanges,
        corrections: ocr::PageCorrections,
        end: u32,
        elapsed: f64,
        metadata: f64,
    ) {
        self.page_ranges
            .append(&mut self.markdown, self.pages, text.trim(), ranges);
        self.page_corrections.append(corrections, self.pages, None);
        self.pages = end;
        self.ocr_ms += elapsed;
        self.metadata_ms += metadata;
    }
}

// Reuse only a contiguous prefix with the same input, model and split policy.
fn restore(
    c: &mut Connection,
    id: i64,
    digest: &[u8],
    pages: u32,
    model: Option<&str>,
) -> Result<Transcript> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let mut transcript = Transcript::default();
    let mut reset = false;
    {
        let mut query = tx.prepare(
            "SELECT version,source_sha256,start_page,end_page,markdown,ocr_ms,metadata_ms,page_ranges,page_corrections,ocr_model
             FROM ocr_refresh_parts WHERE document_id=? ORDER BY start_page",
        )?;
        let mut rows = query.query([id])?;
        while let Some(row) = rows.next()? {
            let start = row.get::<_, u32>(2)?;
            let end = row.get::<_, u32>(3)?;
            let text = row.get_ref(4)?.as_str()?;
            let elapsed = row.get::<_, f64>(5)?;
            let metadata = row.get::<_, f64>(6)?;
            if row.get::<_, i64>(0)? != VERSION
                || row.get_ref(1)?.as_blob()? != digest
                || row.get::<_, Option<String>>(9)?.as_deref() != model
                || start != transcript.pages
                || end <= start
                || end > pages
                || text.trim().is_empty()
                || !elapsed.is_finite()
                || !metadata.is_finite()
            {
                reset = true;
                break;
            }
            let Ok(ranges) = ocr::PageRanges::restore(row.get(7)?, text, end - start) else {
                reset = true;
                break;
            };
            let raw: Option<String> = row.get(8)?;
            let Ok(corrections) = ocr::PageCorrections::restore(raw.as_deref(), end - start) else {
                reset = true;
                break;
            };
            transcript.add(text, ranges, corrections, end, elapsed, metadata);
        }
    }
    if reset {
        discard(&tx, id)?;
        transcript = Transcript::default();
    }
    tx.commit()?;
    Ok(transcript)
}

// The section and original PDF have already failed or exceeded the upload
// limit. Try the whole sheet with a different renderer. Only a rejection
// during inference warrants spending another call on a smaller input.
async fn recognize_sheet(
    app: &App,
    client: &Client,
    job: &Job,
    start: u32,
) -> Result<ocr::Checkpoint> {
    let png = source::raster(&job.path, start, 216).await?;
    let code = match ocr::recognize(app, client, png, 1).await {
        Ok(result) => return Ok(result),
        Err(e) => match status(&e) {
            Some(code @ (413 | 422 | 502)) => code,
            _ => return Err(e),
        },
    };
    eprintln!(
        "Refresh {} page {}: retrying at 120 dpi after HTTP {code}",
        job.id,
        start + 1
    );
    let png = source::raster(&job.path, start, 120).await?;
    ocr::recognize(app, client, png, 1).await
}

async fn recognize_pdf(
    app: &App,
    client: &Client,
    job: &Job,
    pages: u32,
    digest: Vec<u8>,
) -> Result<Option<Transcript>> {
    let id = job.id;
    let key = digest.clone();
    let model = client.ocr_model().map(str::to_owned);
    let mut text = app
        .db(move |c| restore(c, id, &key, pages, model.as_deref()))
        .await?;
    let mut stack = vec![(0, pages)];
    let mut started = Instant::now();
    while let Some((start, end)) = stack.pop() {
        if end <= text.pages {
            continue;
        }
        let mut result = None;
        if start >= text.pages {
            if let Some(bytes) = source::section(&job.path, pages, start, end).await? {
                match ocr::recognize(app, client, bytes, end - start).await {
                    Ok(output) => result = Some(output),
                    Err(e) if matches!(status(&e), Some(413 | 422 | 502 | 504)) => (),
                    Err(e) => return Err(e),
                }
            }
        }
        let checkpoint = match result {
            Some(value) => value,
            None if end - start > 1 => {
                let mid = start + (end - start) / 2;
                stack.extend([(mid, end), (start, mid)]);
                continue;
            }
            None => recognize_sheet(app, client, job, start).await?,
        };
        ensure!(text.pages == start);
        let elapsed = started.elapsed().as_secs_f64() * 1000.;
        let key = digest.clone();
        let model = client.ocr_model().map(str::to_owned);
        let part = app.db(move |c| {
            let ocr::Checkpoint { result, crops, batch } = checkpoint;
            let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
            if !pending(&tx, id)? {
                return Ok(None);
            }
            let metadata = result.metadata_ms.unwrap_or_default();
            tx.execute(
                "INSERT INTO ocr_refresh_parts(
                     document_id,version,source_sha256,start_page,end_page,markdown,ocr_ms,metadata_ms,page_ranges,page_corrections,ocr_model
                 ) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
                params![id, VERSION, key, start, end, result.markdown, elapsed, metadata, result.page_ranges.json()?, result.page_corrections.json()?, model],
            )?;
            tx.execute(
                "DELETE FROM document_images WHERE document_id=? AND stage_page>=?",
                params![id, start],
            )?;
            images::insert(&tx, id, Some(start), crops)?;
            tx.commit()?;
            drop(batch);
            Ok(Some((result, metadata)))
        }).await?;
        let Some((result, metadata)) = part else {
            return Ok(None);
        };
        // A legacy server can supply a whole-document title in this case.
        if start == 0 && end == pages {
            text.suggested_title = result.title;
        }
        text.add(
            &result.markdown,
            result.page_ranges,
            result.page_corrections,
            end,
            elapsed,
            metadata,
        );
        started = Instant::now();
    }
    if source::digest(&job.path).await? != digest {
        app.db(move |c| {
            let tx = c.transaction()?;
            discard(&tx, id)?;
            tx.commit()?;
            Ok(())
        })
        .await?;
        anyhow::bail!("Source changed during recognition");
    }
    ensure!(text.pages == pages);
    Ok(Some(text))
}

async fn extract(app: &App, client: &Client, job: &Job) -> Result<()> {
    let start = Instant::now();
    let id = job.id;
    let mut images = None;
    let text = match source::load(&job.path, &job.mime).await? {
        Source::Image(bytes) => {
            let ocr::Checkpoint {
                result,
                crops,
                batch,
            } = ocr::recognize(app, client, bytes, 1).await?;
            images = Some((crops, batch));
            Transcript {
                markdown: result.markdown,
                suggested_title: result.title,
                page_ranges: result.page_ranges,
                page_corrections: result.page_corrections,
                pages: 1,
                ocr_ms: start.elapsed().as_secs_f64() * 1000.,
                metadata_ms: result.metadata_ms.unwrap_or_default(),
            }
        }
        Source::Pdf { pages, digest } => {
            let Some(text) = recognize_pdf(app, client, job, pages, digest).await? else {
                return Ok(());
            };
            text
        }
        Source::Csv(markdown) => Transcript {
            markdown,
            ..Default::default()
        },
    };
    let path = job.path.to_string_lossy().into_owned();
    app.db(move |c| {
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let measured = text.pages != 0;
        let n = tx.execute(
            "UPDATE ocr_refresh SET state='staged',markdown=?,page_ranges=?,page_corrections=?,pages=?,ocr_ms=?,metadata_ms=?,suggested_title=?
             WHERE document_id=? AND state='pending'
               AND EXISTS(SELECT 1 FROM documents WHERE id=? AND path=?)",
            params![
                text.markdown,
                text.page_ranges.json()?,
                text.page_corrections.json()?,
                measured.then_some(text.pages),
                measured.then_some(text.ocr_ms),
                measured.then_some(text.metadata_ms),
                text.suggested_title,
                id,
                id,
                path,
            ],
        )?;
        if n == 0 {
            return Ok(());
        }
        // Keep the image locks through commit even when OCR text is unchanged.
        let mut batch = None;
        if let Some((crops, guard)) = images {
            batch = guard;
            discard(&tx, id)?;
            images::insert(&tx, id, Some(0), crops)?;
        } else if !measured {
            discard(&tx, id)?;
        }
        tx.execute("DELETE FROM ocr_refresh_parts WHERE document_id=?", [id])?;
        tx.commit()?;
        drop(batch);
        Ok(())
    })
    .await?;
    Ok(())
}

fn status(error: &anyhow::Error) -> Option<u16> {
    if error.is::<ocr::Rejected>() {
        return Some(422);
    }
    match error.downcast_ref::<ProviderError>()? {
        ProviderError::Status(code) => Some(*code),
        _ => None,
    }
}

fn lock_file(app: &App, name: &str) -> Result<File> {
    Ok(File::options()
        .create(true)
        .append(true)
        .open(app.dir.join(name))?)
}

async fn wait_for_lock(file: File) -> Result<File> {
    Ok(tokio::task::spawn_blocking(move || {
        file.lock()?;
        std::io::Result::Ok(file)
    })
    .await??)
}

pub async fn run(app: &App, action: &str) -> Result<()> {
    // Only real writers compete for refresh.lock. A briefly active observer
    // must never make a CLI command fail or silently skip a requested resume.
    let writer = lock_file(app, "refresh.lock")?;
    writer.try_lock().context("Another refresh is running")?;
    let _lifetime = wait_for_lock(lock_file(app, "refresh.watch")?).await?;
    super::events::signal(&app.dir, super::events::START)?;
    let result = process(app, action, true, false, None).await;
    drop(writer);
    result
}

// Observe a writer already running at startup, or one that signaled before
// changing SQLite. Release the observation lock before taking any other lock.
pub(super) async fn after_writer(app: &App, resume: bool, legacy: Option<&Client>) -> Result<()> {
    drop(wait_for_lock(lock_file(app, "refresh.watch")?).await?);
    app.wake.notify_one();
    app.image_cleanup.notify_one();
    // User requests always recover, even when automatic CLI backfill
    // recovery is disabled. The same writer lock prevents double inference.
    if app.db(move |c| Ok(next(c, !resume)?.is_some())).await? {
        let _writer = wait_for_lock(lock_file(app, "refresh.lock")?).await?;
        process(app, "--resume", false, !resume, legacy).await?;
    }
    Ok(())
}

async fn process(
    app: &App,
    action: &str,
    external: bool,
    requested_only: bool,
    legacy: Option<&Client>,
) -> Result<()> {
    let mut db = app.connect()?;
    prepare(&mut db, action)?;
    let mut count = 0;
    while let Some(job) = next(&mut db, requested_only)? {
        // Pin one client through every section and fallback of this PDF.
        let client = if external {
            app.models.for_refresh(&db)?
        } else {
            legacy.cloned().unwrap_or_else(|| app.models.client())
        };
        let result = extract(app, &client, &job).await;
        if let Err(error) = result {
            // Transport, storage and transaction failures can be retried from
            // the latest checkpoint. Never consume tasks during an outage.
            if error.is::<rusqlite::Error>()
                || (error.is::<ProviderError>()
                    && !matches!(status(&error), Some(400 | 413 | 415 | 422 | 502)))
                || error
                    .downcast_ref::<std::io::Error>()
                    .is_some_and(|e| e.kind() != std::io::ErrorKind::NotFound)
            {
                return Err(error).context("Refresh interrupted, use --resume");
            }
            // Keep verified sections private until the user or CLI retries.
            // Avoid logging paths, endpoints or text from the AI response.
            let reason = match status(&error) {
                Some(code) => format!("ocr-http-{code}"),
                None if error.is::<std::io::Error>() => "missing-file".into(),
                None if error.is::<serde_json::Error>() => "invalid-ocr-json".into(),
                None => "extraction-failed".into(),
            };
            db.execute(
                "UPDATE ocr_refresh SET state='failed',error=?
                 WHERE document_id=? AND state='pending'",
                params![reason, job.id],
            )?;
            let detail = error
                .downcast_ref::<&'static str>()
                .copied()
                .unwrap_or(&reason);
            eprintln!(
                "Refresh {} failed ({detail}), retaining previous OCR",
                job.id
            );
        }
        if external {
            super::events::signal(&app.dir, super::events::COMMIT)?;
        } else {
            app.wake.notify_one();
            app.image_cleanup.notify_one();
        }
        count += 1;
        if count % 10 == 0 {
            println!("Processed {count} refresh jobs");
        }
    }
    if count > 0 {
        println!("Refresh jobs processed: {count}");
    }
    Ok(())
}
