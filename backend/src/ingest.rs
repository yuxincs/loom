//! Durable upload work. One process owns a library and its single ingestion
//! worker. The OS drops the lock on exit, including an ungraceful exit.
use crate::{chunks, collections, images, inference::ProviderError, metrics, ocr, App};
use anyhow::{ensure, Context, Result};
use rusqlite::{params, Connection, OptionalExtension, TransactionBehavior};
use std::{
    fs::File,
    path::Path,
    time::{Duration, Instant},
};

pub fn lock(dir: &Path) -> Result<File> {
    let file = File::options()
        .create(true)
        .truncate(false)
        .write(true)
        .open(dir.join("core.lock"))?;
    file.try_lock()
        .context("Cannot acquire exclusive Loom library lock")?;
    Ok(file)
}

pub fn init(c: &Connection) -> Result<()> {
    c.execute_batch(
        "CREATE TABLE IF NOT EXISTS ingest_jobs (
           document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
           stage TEXT NOT NULL DEFAULT 'ocr' CHECK (stage IN ('ocr','index')),
           attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts>=0),
           retry_at INTEGER NOT NULL DEFAULT 0
         );
         CREATE INDEX IF NOT EXISTS ingest_due ON ingest_jobs(retry_at,document_id);
         INSERT OR IGNORE INTO ingest_jobs(document_id)
             SELECT id FROM documents WHERE status='processing';",
    )?;
    Ok(())
}

pub fn enqueue(
    tx: &rusqlite::Transaction<'_>,
    title: &str,
    pages: u32,
    mime: &str,
    path: &str,
) -> Result<i64> {
    tx.execute(
        "INSERT INTO documents(title,pages,mime,path) VALUES(?,?,?,?)",
        params![title, pages, mime, path],
    )?;
    let id = tx.last_insert_rowid();
    tx.execute("INSERT INTO ingest_jobs(document_id) VALUES(?)", [id])?;
    Ok(id)
}

struct Job {
    id: i64,
    path: String,
    stage: String,
    attempts: u32,
    pages: Option<u32>,
    untitled_text: Option<String>,
}

// Read the earliest persisted deadline after draining all runnable work.
// If an upload commits concurrently its Notify permit survives until we wait.
pub fn next_delay(c: &mut Connection) -> Result<Option<Duration>> {
    // Use the same clock and precision here and in next(), including when
    // the persisted Unix timestamp contains fractional seconds.
    let seconds: Option<f64> = c
        .query_row(
            "SELECT max(0.0, retry_at - unixepoch('subsec'))
             FROM ingest_jobs JOIN documents ON id=document_id
             WHERE status='processing' ORDER BY retry_at,document_id LIMIT 1",
            [],
            |row| row.get(0),
        )
        .optional()?;
    Ok(seconds.map(Duration::try_from_secs_f64).transpose()?)
}

fn next(c: &mut Connection) -> Result<Option<Job>> {
    Ok(c.query_row(
        "SELECT id,path,stage,attempts,pages,
                CASE WHEN stage='index' AND title='' THEN content END FROM ingest_jobs j JOIN documents ON id=j.document_id
         WHERE status='processing' AND retry_at<=unixepoch('subsec')
         ORDER BY retry_at,document_id LIMIT 1",
        [],
        |r| {
            Ok(Job {
                id: r.get(0)?,
                path: r.get(1)?,
                stage: r.get(2)?,
                attempts: r.get(3)?,
                pages: r.get(4)?,
                untitled_text: r.get(5)?,
            })
        },
    )
    .optional()?)
}

// Publish a locally extracted or legacy title with OCR. An empty title at
// the index stage is a durable request for model-generated metadata.
fn checkpoint(
    c: &mut Connection,
    job: &Job,
    result: ocr::Checkpoint,
    elapsed: f64,
) -> Result<bool> {
    let ocr::Checkpoint {
        result,
        crops,
        batch,
    } = result;
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let updated = tx.execute(
        "UPDATE documents SET title=CASE WHEN title='' THEN coalesce(?1,'') ELSE title END,
             content=?2,page_ranges=?3,pages=?4,page_corrections=?7
         WHERE id=?5 AND path=?6 AND status='processing'
           AND EXISTS(SELECT 1 FROM ingest_jobs WHERE document_id=?5 AND stage='ocr')",
        params![
            result.title,
            result.markdown,
            result.page_ranges.json()?,
            job.pages,
            job.id,
            job.path,
            result.page_corrections.json()?
        ],
    )?;
    if updated == 1 {
        images::insert(&tx, job.id, None, crops)?;
        tx.execute(
            "UPDATE ingest_jobs SET stage='index',attempts=0,retry_at=0 WHERE document_id=?",
            [job.id],
        )?;
        metrics::record(&tx, "ocr", elapsed)?;
        if let Some(ms) = result.metadata_ms {
            metrics::record(&tx, "metadata", ms)?;
        }
    }
    tx.commit()?;
    drop(batch); // Unlock only after the image references are durable.
    Ok(updated == 1)
}

fn publish(c: &mut Connection, id: i64) -> Result<()> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    if tx.execute(
        "DELETE FROM ingest_jobs WHERE document_id=? AND stage='index'",
        [id],
    )? == 1
    {
        chunks::index_document(&tx, id)?;
        ensure!(
            tx.execute(
                "UPDATE documents SET status='ready' WHERE id=? AND status='processing'",
                [id]
            )? == 1
        );
        crate::duplicates::publish_text(&tx, id)?;
        collections::queue_document(&tx, id)?;
    }
    tx.commit()?;
    Ok(())
}

fn retryable(error: &anyhow::Error, attempts: u32) -> bool {
    if error.is::<ocr::Rejected>() {
        return false;
    }
    match error.downcast_ref::<ProviderError>() {
        // Repeating an upload rejected by the provider cannot fix the input.
        Some(ProviderError::Status(400 | 413 | 415 | 422)) => false,
        // Limit repeated extraction, decoding and local processing failures.
        Some(ProviderError::Status(502) | ProviderError::Decode) | None => attempts < 4,
        Some(_) => true,
    }
}

fn failed(c: &mut Connection, job: &Job, retry: bool) -> Result<()> {
    let tx = c.transaction()?;
    if retry {
        let delay = (2u32 << job.attempts.min(8)).min(300);
        tx.execute(
            "UPDATE ingest_jobs SET attempts=attempts+1,retry_at=unixepoch()+?
                    WHERE document_id=? AND stage=?",
            params![delay, job.id, job.stage],
        )?;
    } else if tx.execute(
        "DELETE FROM ingest_jobs WHERE document_id=? AND stage=?",
        params![job.id, job.stage],
    )? == 1
    {
        tx.execute(
            "UPDATE documents SET status='failed' WHERE id=? AND status='processing'",
            [job.id],
        )?;
    }
    tx.commit()?;
    Ok(())
}

// Commit the title before indexing. A slow or unavailable metadata provider
// must not require another OCR pass, and indexing retries reuse the title.
async fn index(app: &App, id: i64, text: Option<String>) -> Result<()> {
    if let Some(text) = text {
        let started = Instant::now();
        let title = app.models.client().title(&text).await?;
        let ms = started.elapsed().as_secs_f64() * 1000.;
        app.db(move |c| {
            let tx = c.transaction()?;
            if tx.execute(
                "UPDATE documents SET title=? WHERE id=? AND title='' AND status='processing'
                AND EXISTS(SELECT 1 FROM ingest_jobs WHERE document_id=? AND stage='index')",
                params![title, id, id],
            )? == 1
            {
                metrics::record(&tx, "metadata", ms)?;
            }
            tx.commit()?;
            Ok(())
        })
        .await?;
        crate::files::finish(app, &[id]).await;
    }
    let wake = app.collection_wake.clone();
    app.db(move |c| {
        publish(c, id)?;
        wake.notify_one();
        Ok(())
    })
    .await
}

pub async fn advance(app: &App) -> Result<bool> {
    let Some(mut job) = app.db(next).await? else {
        return Ok(false);
    };
    let id = job.id;
    let error = if job.stage == "index" {
        index(app, id, job.untitled_text.take()).await.err()
    } else {
        let start = Instant::now();
        let client = app.models.client();
        let response = async {
            let data = tokio::fs::read(&job.path).await?;
            // New uploads have a verified page count. For an older pending
            // job without one, recover it before validating the page map.
            if job.pages.is_none_or(|n| n == 0) {
                job.pages = if data.starts_with(b"%PDF-") {
                    crate::media::pdf_page_count(Path::new(&job.path)).await?
                } else {
                    Some(1)
                };
            }
            ocr::recognize(app, &client, data, job.pages.context("Missing page count")?).await
        }
        .await;
        match response {
            Ok(mut result) => {
                let elapsed = start.elapsed().as_secs_f64() * 1000.;
                if result.result.title.is_none() && client.local_metadata() {
                    let started = Instant::now();
                    result.result.title = tokio::task::block_in_place(|| {
                        crate::metadata::extract(&result.result.markdown)
                    });
                    result.result.metadata_ms = Some(started.elapsed().as_secs_f64() * 1000.);
                }
                if !app
                    .db(move |c| checkpoint(c, &job, result, elapsed))
                    .await?
                {
                    // A deletion during the request can leave unclaimed crops.
                    app.image_cleanup.notify_one();
                } else {
                    crate::files::finish(app, &[id]).await;
                }
                return Ok(true);
            }
            Err(e) => Some(e),
        }
    };
    if let Some(error) = error {
        app.image_cleanup.notify_one();
        let retry = retryable(&error, job.attempts);
        eprintln!("Upload {id} stage {} failed, retry={retry}", job.stage);
        app.db(move |c| failed(c, &job, retry)).await?;
        if !retry {
            app.file_wake.notify_one();
        }
    } else {
        // A blank draft changes its fallback title when indexing ends.
        app.file_wake.notify_one();
    }
    Ok(true)
}
