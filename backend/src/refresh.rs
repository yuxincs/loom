//! Stage OCR by section, then publish each entire document atomically.
pub mod bulk;
pub mod events;
mod source;
use crate::{
    chunks, collections, compose,
    documents::one,
    images,
    inference::{settings::Models, ProviderError},
    metrics, missing, App, Reply,
};
use anyhow::{ensure, Result};
use axum::{
    extract::{Path, Query, State},
    http::StatusCode,
};
use rusqlite::{params, Connection, OptionalExtension, Transaction, TransactionBehavior};
use std::time::Instant;

pub fn init(c: &Connection) -> Result<()> {
    // The CLI and service may start concurrently. Keep each nullable map
    // with its own text so recovery and cascades cannot separate them.
    let tx = Transaction::new_unchecked(c, TransactionBehavior::Immediate)?;
    tx.execute_batch(include_str!("refresh.sql"))?;
    if !tx.column_exists(None, "ocr_refresh_parts", "ocr_model")? {
        tx.execute_batch("ALTER TABLE ocr_refresh_parts ADD COLUMN ocr_model TEXT")?;
    }
    if !tx.column_exists(None, "ocr_refresh", "requested_at")? {
        tx.execute_batch(
            "ALTER TABLE ocr_refresh ADD COLUMN requested_at INTEGER;
                          ALTER TABLE ocr_refresh ADD COLUMN suggested_title TEXT;",
        )?;
    }
    for table in ["documents", "ocr_refresh", "ocr_refresh_parts"] {
        for column in ["page_ranges", "page_corrections"] {
            if !tx.column_exists(None, table, column)? {
                tx.execute_batch(&format!(
                    "ALTER TABLE {table} ADD COLUMN {column} TEXT
                     CHECK ({column} IS NULL OR json_type({column})='array')"
                ))?;
            }
        }
    }
    tx.commit()?;
    images::store::init(c)?;
    // Older builds retained the previous text while re-embedding an OCR
    // replacement. Purge any unfinished copies on upgrade as well.
    c.execute(
        "DELETE FROM previous_chunks WHERE document_id IN
        (SELECT document_id FROM ocr_refresh WHERE state='applied')",
        [],
    )?;
    Ok(())
}

#[derive(serde::Deserialize)]
pub struct ReprocessQuery {
    revision: Option<String>,
}

pub async fn reprocess(
    State(app): State<App>,
    Path(id): Path<i64>,
    Query(query): Query<ReprocessQuery>,
) -> Reply {
    let wake = app.refresh_wake.clone();
    let index = app.wake.clone();
    let cleanup = app.image_cleanup.clone();
    app.request_db(move |c| {
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let (file, map, status) = tx
            .query_row(
                "SELECT path,page_corrections,status FROM documents WHERE id=?",
                [id],
                |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, Option<String>>(1)?,
                        r.get::<_, String>(2)?,
                    ))
                },
            )
            .optional()?
            .ok_or_else(missing)?;
        if query
            .revision
            .is_some_and(|v| v != compose::revision(&file, map.as_deref()))
        {
            return Err(compose::stale());
        }
        if !std::path::Path::new(&file).is_file() {
            return Err(missing());
        }
        // Uploads already run the entire pipeline. For a live replacement,
        // promote the same job. A failed job can also have valid, unpublished
        // sections. The worker checks the file hash and each range on retry.
        if status != "processing" {
            tx.execute(
                "INSERT INTO ocr_refresh(document_id, requested_at)
                 VALUES(?, cast(unixepoch('subsec') * 1000 AS INTEGER))
                 ON CONFLICT(document_id) DO UPDATE SET
                    state=CASE WHEN state='staged' THEN 'staged' ELSE 'pending' END,
                    requested_at=CASE WHEN state IN ('pending','staged')
                        THEN coalesce(requested_at,excluded.requested_at)
                        ELSE excluded.requested_at END,
                    error=NULL",
                [id],
            )?;
        }
        tx.commit()?;
        wake.notify_one();
        index.notify_one();
        cleanup.notify_one();
        Ok(())
    })
    .await?;
    let mut response = one(&app, id).await?;
    *response.status_mut() = StatusCode::ACCEPTED;
    Ok(response)
}

struct Staged {
    id: i64,
    requested: Option<i64>,
    title: Option<String>,
    untitled_text: Option<String>,
}

pub async fn apply_next(app: &App, requested_only: bool) -> Result<bool> {
    let Some(mut staged) = app
        .db(move |c| {
            Ok(c.query_row(
                "SELECT document_id,requested_at,suggested_title,
                 CASE WHEN requested_at IS NOT NULL AND suggested_title IS NULL THEN markdown END
                 FROM ocr_refresh WHERE state='staged' AND (NOT ? OR requested_at IS NOT NULL)
                 ORDER BY requested_at IS NULL,requested_at,document_id LIMIT 1",
                [requested_only],
                |r| {
                    Ok(Staged {
                        id: r.get(0)?,
                        requested: r.get(1)?,
                        title: r.get(2)?,
                        untitled_text: r.get(3)?,
                    })
                },
            )
            .optional()?)
        })
        .await?
    else {
        return Ok(false);
    };
    // Multi-section PDFs need a title based on the assembled transcript.
    // CSVs have no OCR title. Never hold SQLite open during inference.
    let mut extra_ms = 0.;
    if let Some(text) = staged.untitled_text.take() {
        let started = Instant::now();
        match app.models.client().title(&text).await {
            Ok(title) => staged.title = Some(title),
            // A lost connection should retry the staged title, without
            // extracting the document or creating its images a second time.
            Err(e)
                if matches!(
                    e.downcast_ref::<ProviderError>(),
                    Some(
                        ProviderError::Timeout
                            | ProviderError::Connect
                            | ProviderError::Body
                            | ProviderError::Status(500..=599)
                    )
                ) =>
            {
                return Err(e)
            }
            Err(e) => {
                eprintln!("Title generation failed for document {}: {e:#}", staged.id);
                return app
                    .db(move |c| {
                        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
                        if tx.execute(
                            "UPDATE ocr_refresh SET state='failed',error='metadata-failed',
                            markdown=NULL,page_ranges=NULL,page_corrections=NULL
                         WHERE document_id=? AND state='staged' AND requested_at=?",
                            params![staged.id, staged.requested],
                        )? == 1
                        {
                            bulk::discard(&tx, staged.id)?;
                        }
                        tx.commit()?;
                        Ok(true)
                    })
                    .await;
            }
        }
        extra_ms = started.elapsed().as_secs_f64() * 1000.;
    }
    let models = app.models.clone();
    let id = staged.id;
    let published = app
        .db(move |c| publish(c, &models, staged, extra_ms))
        .await?;
    if published {
        crate::files::finish(app, &[id]).await;
    }
    Ok(published)
}

fn publish(c: &mut Connection, models: &Models, staged: Staged, extra_ms: f64) -> Result<bool> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let id = staged.id;
    let manual = staged.requested.is_some();
    let title = if manual { staged.title } else { None };
    let Some((ocr_ms, metadata_ms, changed)) = tx
        .query_row(
            "SELECT ocr_ms,metadata_ms,content<>markdown OR
                NOT EXISTS (SELECT 1 FROM document_chunks WHERE document_id=?1)
           FROM ocr_refresh JOIN documents ON id=document_id
           WHERE document_id=?1 AND state='staged' AND requested_at IS ?2",
            params![id, staged.requested],
            |r| {
                Ok((
                    r.get::<_, Option<f64>>(0)?,
                    r.get::<_, Option<f64>>(1)?,
                    r.get::<_, bool>(2)?,
                ))
            },
        )
        .optional()?
    else {
        // The document was deleted or a background refresh was promoted
        // between selection and publication. Re-read the queue.
        return Ok(true);
    };
    // A new page map can be useful even when the text is identical. An
    // older AI omitting the map can only reuse it for unchanged content.
    tx.execute(
        "UPDATE documents AS d SET content=r.markdown,pages=coalesce(r.pages,d.pages),
             title=coalesce(?1,d.title),status='ready',
             page_corrections=r.page_corrections,
             page_ranges=CASE WHEN d.content=r.markdown AND d.pages IS r.pages
                 THEN coalesce(r.page_ranges,d.page_ranges) ELSE r.page_ranges END
         FROM ocr_refresh AS r WHERE d.id=?2 AND r.document_id=d.id",
        params![title, id],
    )?;
    crate::duplicates::publish_text(&tx, id)?;
    if changed || manual {
        chunks::replace_passages(&tx, id, models.index().as_ref())?;
        collections::queue_document(&tx, id)?;
    }
    images::publish(&tx, id, changed)?;
    // Even an interrupted splitter migration must never expose passages
    // removed by OCR. Remaining vectors belong only to current chunks.
    tx.execute("DELETE FROM previous_chunks WHERE document_id=?", [id])?;
    ensure!(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM document_chunks WHERE document_id=?)",
        [id],
        |row| row.get::<_, bool>(0)
    )?);
    if let Some(ms) = ocr_ms {
        metrics::record(&tx, "ocr", ms)?;
    }
    if metadata_ms.is_some() || manual {
        metrics::record(&tx, "metadata", metadata_ms.unwrap_or_default() + extra_ms)?;
    }
    tx.execute(
        "UPDATE ocr_refresh SET state='applied',markdown=NULL,page_ranges=NULL,page_corrections=NULL,
                suggested_title=NULL,requested_at=NULL WHERE document_id=?",
        [id],
    )?;
    tx.commit()?;
    Ok(true)
}
