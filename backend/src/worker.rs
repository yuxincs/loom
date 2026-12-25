//! Drain runnable work, then wait for a committed change or the next deadline.
//! SQLite holds every job. Notifications may coalesce without losing work.
use crate::{chunks, embeddings, inference::Client, ingest, refresh, App};
use anyhow::Result;
use std::time::{Duration, Instant};
use tokio::sync::Notify;

pub fn start(state: App) {
    tokio::spawn(async move {
        loop {
            match tokio::spawn(run(state.clone())).await {
                Ok(Ok(())) => break,
                Ok(Err(e)) => eprintln!("Worker failed: {e:#}"),
                Err(e) => eprintln!("Worker stopped: {e}"),
            }
            wait_for(&state.wake, Some(Duration::from_secs(5))).await;
            // A rolled-back checkpoint may have left reserved images behind.
            state.image_cleanup.notify_one();
        }
    });
}

// Each notification has one consumer. A permit stays pending even when the
// producer commits between the last SQLite read and entering this wait.
pub(crate) async fn wait_for(wake: &Notify, delay: Option<Duration>) {
    if let Some(delay) = delay {
        let _ = tokio::time::timeout(delay, wake.notified()).await;
    } else {
        wake.notified().await;
    }
}

async fn wait_for_work(app: &App, backoff: Option<Duration>) -> Result<()> {
    let due = app.db(ingest::next_delay).await?;
    wait_for(&app.wake, due.into_iter().chain(backoff).min()).await;
    Ok(())
}

// Only pending vectors and staged publications require model discovery
// retries. A library with no such work can stay offline indefinitely.
async fn discover(
    app: &App,
    client: &Client,
    defer_refresh: bool,
) -> Result<Option<embeddings::Model>> {
    let error = match embeddings::Model::discover(client).await {
        Ok(model) => return Ok(Some(model)),
        Err(e) => e,
    };
    let pending = app
        .db(move |c| {
            Ok(c.query_row(
                "SELECT EXISTS(SELECT 1 FROM pending_embeddings)
             OR EXISTS(SELECT 1 FROM ocr_refresh WHERE state='staged'
                       AND (NOT ? OR requested_at IS NOT NULL))",
                [defer_refresh],
                |row| row.get::<_, bool>(0),
            )?)
        })
        .await?;
    if pending {
        eprintln!("Indexing waiting for AI: {error:#}");
    }
    wait_for_work(app, pending.then_some(Duration::from_secs(5))).await?;
    Ok(None)
}

async fn run(app: App) -> Result<()> {
    // Let an existing backfill finish on the original text for a clean benchmark.
    let defer_refresh = std::env::var_os("LOOM_DEFER_REFRESH").is_some();
    let mut after = (-1_i64, 0_i64);
    let mut check_model = Instant::now();
    loop {
        if ingest::advance(&app).await? {
            after = (-1, 0);
            continue;
        }
        let (client, known, changed) = app.models.indexing();
        let model = match known {
            Some(model) if !client.legacy_embedding() || Instant::now() < check_model => model,
            previous => {
                let Some(current) = discover(&app, &client, defer_refresh).await? else {
                    continue;
                };
                if previous.as_ref() != Some(&current) {
                    let model = current.clone();
                    app.db(move |c| {
                        let tx = c.transaction()?;
                        model.reconcile(&tx)?;
                        tx.commit()?;
                        Ok(())
                    })
                    .await?;
                    app.models.legacy_index(Some(current.clone()));
                    after = (-1, 0);
                }
                // This is a cache expiry during active work, never an idle timer.
                check_model = Instant::now() + Duration::from_secs(30);
                current
            }
        };
        if refresh::apply_next(&app, defer_refresh).await? {
            app.image_cleanup.notify_one();
            app.collection_wake.notify_one();
            after = (-1, 0);
            continue;
        }
        // Round-robin by ordinal so a single long PDF cannot starve other documents.
        let current = model.clone();
        let next = app
            .db(move |c| embeddings::next(c, &current, after))
            .await?;
        if let Some(job) = next {
            let (ordinal, id) = (job.ordinal, job.id);
            after = (ordinal, id);
            let bytes = if let Some(bytes) = job.cached {
                bytes
            } else {
                let Some(result) = changed
                    .run_until_cancelled(app.embed(&client, &job.input, false))
                    .await
                else {
                    after = (-1, 0);
                    continue;
                };
                match result {
                    Ok((source, bytes)) if model.matches(&source, &bytes) => bytes,
                    Ok(_) => {
                        // A deployment changed between discovery and inference.
                        check_model = Instant::now();
                        eprintln!("Embedding model changed, verifying configuration");
                        wait_for_work(&app, Some(Duration::from_secs(1))).await?;
                        continue;
                    }
                    Err(e) => {
                        eprintln!("Embedding failed for {id}/{ordinal}: {e:#}");
                        wait_for_work(&app, Some(Duration::from_secs(3))).await?;
                        continue;
                    }
                }
            };
            let models = app.models.clone();
            app.db(move |c| {
                let tx = c.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
                // An old answer must not consume a replacement ticket created
                // by a concurrent settings update, even for a cache hit.
                if models.index().as_ref() == Some(&model) {
                    chunks::store_embedding(&tx, id, ordinal, &job.input, &model.model_id, &bytes)?;
                }
                tx.commit()?;
                Ok(())
            })
            .await?;
        } else if after != (-1, 0) {
            after = (-1, 0);
        } else {
            wait_for_work(&app, None).await?;
        }
    }
}
