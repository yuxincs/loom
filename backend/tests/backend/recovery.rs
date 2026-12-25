use crate::{
    corpus::{self, PDF_STAMP, STAMP},
    harness::{isolated, until, until_within, Backend, Library, BINARY},
    models::Release,
};
use anyhow::{ensure, Context, Result};
use rusqlite::Connection;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::{
    fs::{self, File},
    path::Path,
    time::Duration,
};

pub async fn run(lib: &Library) -> Result<()> {
    shared(lib).await?;
    restart(lib).await?;
    cancel(lib).await?;
    checkpoints(lib).await?;
    upload_during_backoff(lib).await?;
    delete_in_flight(lib).await?;
    refresh(lib).await?;
    resume_pdf(lib).await?;
    publish_during_refresh(lib).await?;
    supervised_refresh(lib).await?;
    many(lib).await?;
    Ok(())
}

async fn shared(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("deletion"), &lib.runtime.url).await?;
    let a = app.upload(lib.doc("january")).await?;
    let b = app.upload(lib.doc("march")).await?;
    app.wait(2, 30).await?;
    app.audit()?;
    let second = app.json(&format!("/documents/{b}")).await?;
    let route = format!("/documents/{b}/images/{}", second["images"][0]["id"]);
    let png = app
        .get(&route)
        .send()
        .await?
        .error_for_status()?
        .bytes()
        .await?;
    // The PNG must remain retrievable even if the original is unavailable.
    let original: String =
        app.db()?
            .query_row("SELECT path FROM documents WHERE id=?", [b], |r| r.get(0))?;
    let held = app.root.join("held.pdf");
    fs::rename(&original, &held)?;
    app.delete(a).await?;
    ensure!(app.get(&route).send().await?.bytes().await? == png);
    app.audit()?;
    fs::rename(held, original)?;
    // Hold the last copy across the delete. Dropping the lock alone must
    // unblock cleanup, without another HTTP request or a background scan.
    let hash = format!("{:x}", Sha256::digest(&png));
    let lock = File::open(app.root.join("images").join(&hash[..1]))?;
    lock.lock()?;
    app.delete(b).await?;
    ensure!(count(&app.db()?, "pending_image_tasks")? == 1);
    drop(lock);
    until_within("last image removal", Duration::from_secs(3), || {
        Ok(app.audit().is_ok())
    })
    .await?;
    ensure!(app.get(&route).send().await?.status() == 404);
    ensure!(app.json("/documents").await?["total_chunks"] == 0);
    app.stop();
    println!("ok   deleting a shared image only after its final reference");
    Ok(())
}

fn count(db: &Connection, table: &str) -> Result<i64> {
    Ok(db.query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r.get(0))?)
}

async fn restart(lib: &Library) -> Result<()> {
    let root = lib.root.join("restart");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let db = Connection::open(root.join("loom.sqlite"))?;
    // Abort the *real* checkpoint after the file has been synced. Nothing
    // should become visible and the task must survive the rollback.
    db.execute_batch(
        "CREATE TRIGGER interrupted BEFORE INSERT ON document_images
        BEGIN SELECT RAISE(ABORT,'interrupted publication'); END;",
    )?;
    let doc = lib.doc("bicycle");
    let id = app.upload(doc).await?;
    let png: Vec<u8> = serde_json::from_value(doc.record["figures"][0]["png"].clone())?;
    let hash = format!("{:x}", Sha256::digest(&png));
    let dir = root.join("images").join(&hash[..1]);
    let file = dir.join(format!("{hash}.png"));
    until("durable task before publication", || {
        Ok(file.exists() && count(&db, "pending_image_tasks")? == 1)
    })
    .await?;
    app.stop();
    ensure!(count(&db, "document_images")? == 0 && count(&db, "ingest_jobs")? == 1);
    db.execute_batch("DROP TRIGGER interrupted")?;
    // Simulate a torn image instead of assuming an existing file is valid.
    File::options().write(true).open(&file)?.set_len(19)?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    app.wait(1, 30).await?;
    app.audit()?;
    ensure!(fs::read(&file)? == png);
    let first = app.json(&format!("/documents/{id}")).await?;
    ensure!(first["content"] == doc.record["markdown"]);

    // Freeze cleanup before unlink. The task must outlive the cascaded rows.
    let lock = File::open(&dir)?;
    lock.lock()?;
    app.delete(id).await?;
    ensure!(file.exists() && count(&db, "pending_image_tasks")? == 1);
    ensure!(count(&db, "document_images")? == 0 && count(&db, "document_chunks")? == 0);
    app.stop();
    drop(lock);

    // Block the acknowledgement to model a crash after a successful unlink.
    db.execute_batch(
        "CREATE TRIGGER interrupted BEFORE DELETE ON pending_image_tasks
        BEGIN SELECT RAISE(ABORT,'interrupted acknowledgement'); END;",
    )?;
    let offline = "http://127.0.0.1:0/v1";
    let app = Backend::start(root.clone(), offline).await?;
    until("unlinked image", || Ok(!file.exists())).await?;
    app.stop();
    ensure!(count(&db, "pending_image_tasks")? == 1);
    db.execute_batch("DROP TRIGGER interrupted")?;
    let app = Backend::start(root, offline).await?;
    until("idempotent cleanup without inference", || {
        Ok(count(&db, "pending_image_tasks")? == 0)
    })
    .await?;
    app.audit()?;
    println!("ok   torn write, rollback, deletion, lost acknowledgement and offline recovery");
    Ok(())
}

async fn wait_cancelled(lib: &Library, mut release: Release) -> Result<()> {
    tokio::time::timeout(Duration::from_secs(2), release.closed())
        .await
        .context("OCR worker did not cancel on disconnect")?;
    until_within(
        "removing the cancelled request's crops",
        Duration::from_secs(2),
        || {
            Ok(!fs::read_dir(&lib.root)?
                .flatten()
                .any(|e| e.file_name().to_string_lossy().starts_with(".loom-ocr-")))
        },
    )
    .await
}

async fn cancel(lib: &Library) -> Result<()> {
    let root = lib.root.join("disconnect");
    let doc = lib.doc("march");
    let mut record = doc.record.clone();
    record["block"] = json!(true);
    lib.fixtures(&[(doc.key(), record)])?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let id = app.upload(doc).await?;
    let paused = lib.runtime.blocked_ocr(app.pid()).await?;
    // Crops use an anonymous file, even while recognition is blocked.
    ensure!(!fs::read_dir(&lib.root)?
        .flatten()
        .any(|e| e.file_name().to_string_lossy().starts_with(".loom-ocr-")));
    app.stop();
    wait_cancelled(lib, paused).await?;
    lib.fixtures(&[])?;
    let app = Backend::start(root, &lib.runtime.url).await?;
    app.wait(1, 30).await?;
    ensure!(app.json(&format!("/documents/{id}")).await?["title"] == doc.title);
    app.audit()?;
    println!("ok   OCR cancellation, persisted upload, user title and restart");
    Ok(())
}

// Only override the first retry of each stage in this disposable library.
// Check the normal two-second backoff in the same SQLite step that sets it,
// then persist the test deadline before Backend can arm its timer.
fn first_retry_after(db: &Connection, delay: Duration) -> Result<()> {
    db.execute_batch(&format!(
        "CREATE TRIGGER first_retry AFTER UPDATE OF attempts ON ingest_jobs
         WHEN NEW.attempts=1 BEGIN
           SELECT RAISE(ABORT, 'unexpected initial backoff') WHERE NEW.retry_at != unixepoch()+2;
           UPDATE ingest_jobs SET retry_at=unixepoch('subsec')+{}/1000.0
             WHERE document_id=NEW.document_id;
         END;",
        delay.as_millis()
    ))?;
    Ok(())
}

async fn checkpoints(lib: &Library) -> Result<()> {
    let root = lib.root.join("checkpoints");
    let doc = lib.doc("january");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let db = Connection::open(root.join("loom.sqlite"))?;
    first_retry_after(&db, Duration::from_millis(200))?;
    let retrying = |stage: &str| -> Result<bool> {
        Ok(db.query_row(
            "SELECT EXISTS(SELECT 1 FROM ingest_jobs
             WHERE stage=? AND attempts>0 AND retry_at>0)",
            [stage],
            |row| row.get(0),
        )?)
    };
    // A malformed crop must fail the entire checkpoint.
    let mut broken = doc.record.clone();
    broken["figures"][0]["png"] = json!([0, 1, 2]);
    lib.fixtures(&[(doc.key(), broken.clone())])?;
    let id = app.upload(doc).await?;
    until("OCR backoff", || retrying("ocr")).await?;
    app.stop();
    ensure!(count(&db, "document_images")? == 0 && count(&db, "latency_samples")? == 0);

    // Let OCR succeed, then roll back the indexing transaction.
    lib.fixtures(&[])?;
    db.execute_batch(
        "CREATE TRIGGER interrupted BEFORE INSERT ON document_chunks
         BEGIN SELECT RAISE(ABORT,'interrupted indexing'); END;",
    )?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    until_within("indexing backoff", Duration::from_secs(4), || {
        retrying("index")
    })
    .await?;
    app.stop();
    ensure!(count(&db, "document_images")? == 1 && count(&db, "document_chunks")? == 0);
    db.execute_batch("DROP TRIGGER interrupted")?;

    // A second OCR would now fail. Interrupt the first embedding instead.
    lib.fixtures(&[(doc.key(), broken)])?;
    let runtime = &lib.runtime;
    let calls = || runtime.embeddings.calls.lock().unwrap().len();
    let before = calls();
    let paused = runtime.embeddings.pause_next();
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let mut inference = tokio::time::timeout(Duration::from_secs(4), paused).await??;
    ensure!(count(&db, "ingest_jobs")? == 0);
    ensure!(app.json("/metrics").await?["pending_chunks"] == 1);
    // The text is readable even while the search vector is still in flight.
    let detail = app.json(&format!("/documents/{id}")).await?;
    ensure!(detail["status"] == "ready" && detail["processing_stage"] == "indexing");
    ensure!(detail["content"] == doc.record["markdown"]);
    ensure!(app.json("/documents").await?["documents"][0]["processing_stage"] == "indexing");
    app.stop();
    tokio::time::timeout(Duration::from_secs(5), inference.closed()).await?;

    let app = Backend::start(root, &lib.runtime.url).await?;
    app.wait(1, 30).await?;
    ensure!(calls() == before + 2);
    let detail = app.json(&format!("/documents/{id}")).await?;
    ensure!(detail.get("processing_stage").is_none());
    ensure!(app.json("/documents").await?["documents"][0]
        .get("processing_stage")
        .is_none());
    ensure!(detail["content"] == doc.record["markdown"]);
    let end = detail["content"].as_str().unwrap().chars().count();
    ensure!(detail["page_ranges"] == json!([{"page":1,"start":0,"end":end}]));
    ensure!(
        db.query_row(
            "SELECT count(*) FROM latency_samples WHERE name='ocr'",
            [],
            |r| r.get::<_, i64>(0),
        )? == 1
    );
    app.audit()?;
    lib.fixtures(&[])?;
    println!(
        "ok   invalid crop retry, indexing rollback and interrupted embedding without repeat OCR"
    );
    Ok(())
}

async fn upload_during_backoff(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("preemption"), &lib.runtime.url).await?;
    let doc = lib.doc("ledger");
    let mut broken = doc.record.clone();
    // Even when all endpoints are in bounds, overlapping pages are invalid.
    broken["page_ranges"][1]["start"] = json!(1);
    lib.fixtures(&[(doc.key(), broken)])?;
    let db = Connection::open(app.root.join("loom.sqlite"))?;
    first_retry_after(&db, Duration::from_secs(60))?;
    let created = app.upload_detail(doc).await?;
    let delayed = created["id"].as_i64().context("missing upload ID")?;
    let sleeping = || -> Result<bool> {
        Ok(db.query_row(
            "SELECT EXISTS(SELECT 1 FROM ingest_jobs
             WHERE document_id=? AND attempts=1 AND retry_at>unixepoch('subsec'))",
            [delayed],
            |row| row.get(0),
        )?)
    };
    until("persisted backoff", sleeping).await?;
    // The upload response, library and reader must all expose the original
    // before OCR succeeds. Rendering page two needs the PDF's own page count.
    let list = app.json("/documents").await?;
    let unpublished = app.json(&format!("/documents/{delayed}")).await?;
    for entry in [&created, &list["documents"][0], &unpublished] {
        ensure!(entry["id"] == delayed && entry["original"] == true);
        ensure!(entry["mime"] == "application/pdf" && entry["pages"] == 2);
        ensure!(entry["status"] == "processing" && entry["processing_stage"] == "ocr");
    }
    ensure!(unpublished["content"] == "" && unpublished["page_ranges"] == json!([]));
    let original = app
        .get(&format!("/documents/{delayed}/file"))
        .send()
        .await?
        .error_for_status()?;
    ensure!(original.bytes().await?.as_ref() == doc.bytes);
    let preview = app
        .get(&format!("/documents/{delayed}/thumbnail?page=2&width=96"))
        .send()
        .await?
        .error_for_status()?;
    ensure!(preview.headers()["content-type"] == "image/jpeg");
    image::load_from_memory(&preview.bytes().await?)?;
    lib.fixtures(&[])?;
    let fresh = app.upload(lib.doc("hotel")).await?;
    until_within(
        "upload interrupting backoff",
        Duration::from_secs(3),
        || {
            Ok(db.query_row(
                "SELECT EXISTS(SELECT 1 FROM document_chunks
             WHERE document_id=? AND vector IS NOT NULL)",
                [fresh],
                |row| row.get(0),
            )?)
        },
    )
    .await?;
    ensure!(
        sleeping()?,
        "unrelated upload bypassed the delayed job's deadline"
    );
    app.delete(delayed).await?;
    app.wait(1, 30).await?;
    app.audit()?;
    println!("ok   PDF preview before OCR and fresh upload during persisted backoff");
    Ok(())
}

async fn delete_in_flight(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("delete-in-flight"), &lib.runtime.url).await?;
    let doc = lib.doc("bicycle");
    let mut record = doc.record.clone();
    record["block"] = json!(true);
    lib.fixtures(&[(doc.key(), record)])?;
    let id = app.upload(doc).await?;
    let paused = lib.runtime.blocked_ocr(app.pid()).await?;
    app.delete(id).await?;
    ensure!(paused.send(()).is_ok());

    // The next upload cannot finish until the worker has handled the late reply.
    let next = app.upload(lib.doc("hotel")).await?;
    ensure!(next > id);
    app.wait(1, 30).await?;
    until("discarded OCR image cleanup", || Ok(app.audit().is_ok())).await?;
    ensure!(app.get(&format!("/documents/{id}")).send().await?.status() == 404);
    ensure!(count(&app.db()?, "document_images")? == 0);
    lib.fixtures(&[])?;
    println!("ok   deletion during OCR discards late results and preserves monotonic IDs");
    Ok(())
}

fn bulk_command(root: &Path, inference: &str, action: &str) -> tokio::process::Command {
    let mut command = isolated(BINARY, root);
    command
        .env("LOOM_INFERENCE_URL", inference)
        .args(["refresh", action]);
    let mut command = tokio::process::Command::from(command);
    command.kill_on_drop(true);
    command
}

pub(super) async fn bulk(root: &Path, inference: &str, action: &str) -> Result<()> {
    let status = tokio::time::timeout(
        Duration::from_secs(30),
        bulk_command(root, inference, action).status(),
    )
    .await??;
    ensure!(status.success(), "bulk OCR failed");
    Ok(())
}

async fn refresh(lib: &Library) -> Result<()> {
    let runtime = &lib.runtime;
    let calls = || runtime.embeddings.calls.lock().unwrap().len();
    let root = lib.root.join("refresh");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let invoice = lib.doc("january");
    let ledger = lib.doc("ledger");
    let id = app.upload(invoice).await?;
    let ledger_id = app.upload(ledger).await?;
    app.wait(2, 30).await?;
    let gauges = crate::collections::save(&app, None, "Equipment", "Rain gauge").await?;
    crate::collections::members(&app, gauges, &[ledger_id]).await?;
    let before = app.json(&format!("/documents/{id}")).await?;
    let old_url = format!("/documents/{id}/images/{}", before["images"][0]["id"]);
    let prior_calls = calls();
    let previous = app.json("/documents").await?["total_chunks"]
        .as_u64()
        .unwrap();
    let db = app.db()?;
    app.stop();

    // Change only the PNG for the invoice. Shorten the ledger enough to
    // retire its last chunk. A separate Backend process stages the new results.
    let mut updated = invoice.record.clone();
    let replacement = corpus::stamp([214, 105, 18])?;
    updated["figures"][0]["png"] = json!(replacement);
    // The heading contains both a non-BMP character and a combining mark.
    // UTF-8 bytes, UTF-16 code units and grapheme counts all give wrong offsets.
    let heading = "# Greenhouse Supply Ledger 🪴 e\u{301}";
    let text = format!("{heading}\n\nReplaced by inventory DEW-910.");
    let split = heading.chars().count();
    let end = text.chars().count();
    let mut shorter = json!({"pages":2,"markdown":text,"page_ranges":[
        {"page":1,"start":0,"end":split},
        {"page":2,"start":split+2,"end":end}
    ]});
    let path = format!("/documents/{ledger_id}");
    lib.fixtures(&[
        (invoice.key(), updated.clone()),
        (ledger.key(), shorter.clone()),
    ])?;
    bulk(&root, &lib.runtime.url, "--start").await?;
    ensure!(count(&db, "document_images")? == 2 && count(&db, "pending_image_tasks")? == 0);
    ensure!(count(&db, "ocr_refresh_parts")? == 0);
    ensure!(
        db.query_row(
            "SELECT count(*) FROM ocr_refresh WHERE state='staged'",
            [],
            |r| r.get::<_, u32>(0)
        )? == 2
    );
    ensure!(count(&db, "document_chunks")? == previous as i64);
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    until("atomic refresh", || {
        Ok(db.query_row(
            "SELECT count(*) FROM ocr_refresh WHERE state='applied'",
            [],
            |r| r.get::<_, usize>(0),
        )? == 2)
    })
    .await?;
    app.wait(2, 30).await?;
    until("retiring replaced crops", || {
        Ok(count(&db, "pending_image_tasks")? == 0)
    })
    .await?;
    ensure!(
        calls() == prior_calls + 1,
        "unchanged input was re-embedded"
    );
    ensure!(app.search(json!({"q":"DEW-910"})).await?["total"] == 1);
    ensure!(app.search(json!({"q":"Rain gauge"})).await?["total"] == 0);
    crate::collections::members(&app, gauges, &[]).await?;
    ensure!(app.json("/documents").await?["total_chunks"] == 2 && previous > 2);
    ensure!(app.get(&old_url).send().await?.status() == 404);
    let after = app.json(&format!("/documents/{id}")).await?;
    let new_url = format!("/documents/{id}/images/{}", after["images"][0]["id"]);
    ensure!(app.get(&new_url).send().await?.bytes().await?.as_ref() == replacement);
    let revised = app.json(&path).await?;
    ensure!(revised["content"] == text && revised["page_ranges"] == shorter["page_ranges"]);
    app.audit()?;
    app.stop();

    // Moving the same text to the second page must replace the old ranges
    // without scheduling any new embeddings.
    shorter["page_ranges"] = json!([
        {"page":1,"start":0,"end":0},
        {"page":2,"start":0,"end":end}
    ]);
    lib.fixtures(&[(invoice.key(), updated), (ledger.key(), shorter.clone())])?;
    bulk(&root, &lib.runtime.url, "--start").await?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    until("identical refresh", || {
        Ok(db.query_row(
            "SELECT count(*) FROM ocr_refresh WHERE state='applied'",
            [],
            |r| r.get::<_, usize>(0),
        )? == 2)
    })
    .await?;
    app.wait(2, 30).await?;
    ensure!(calls() == prior_calls + 1);
    let moved = app.json(&path).await?;
    ensure!(moved["content"] == text && moved["page_ranges"] == shorter["page_ranges"]);
    let invoice_path = format!("/documents/{id}");
    let current = app.json(&invoice_path).await?;

    // Invalid ranges must never replace previously published text or pages.
    // The first uses UTF-16 offsets. The second leaves a letter unassigned.
    let past_end = json!({"pages":1,"markdown":"🧾","page_ranges":[
        {"page":1,"start":0,"end":2}
    ]});
    let gap = json!({"pages":2,"markdown":"ABC","page_ranges":[
        {"page":1,"start":0,"end":1}, {"page":2,"start":2,"end":3}
    ]});
    lib.fixtures(&[(invoice.key(), past_end), (ledger.key(), gap)])?;
    bulk(&root, &lib.runtime.url, "--start").await?;
    ensure!(db.query_row(
        "SELECT count(*)=2 FROM ocr_refresh WHERE state='failed'",
        [],
        |r| r.get::<_, bool>(0)
    )?);
    ensure!(app.json(&path).await? == moved);
    ensure!(app.json(&invoice_path).await? == current);
    app.audit()?;
    app.stop();
    lib.fixtures(&[])?;

    // Restore an old-model library fixture, then run the real startup reconciliation.
    Connection::open(root.join("loom.sqlite"))?
        .execute("UPDATE document_chunks SET model='older-version'", [])?;
    let app = Backend::start(root, &lib.runtime.url).await?;
    until("model reconciliation", || Ok(calls() == prior_calls + 3)).await?;
    app.wait(2, 30).await?;
    app.audit()?;
    println!("ok   staged OCR, stale image and chunk removal, reuse and model changes");
    Ok(())
}

// Allow scheduling jitter but catch a regression to the five-second idle poll.
pub(super) async fn expect_publication(db: &Connection, id: i64, pages: u32) -> Result<()> {
    until_within("refresh publication", Duration::from_secs(3), || {
        Ok(db.query_row(
            "SELECT state='applied' AND pages=? FROM ocr_refresh WHERE document_id=?",
            rusqlite::params![pages, id],
            |r| r.get(0),
        )?)
    })
    .await
}

async fn publish_during_refresh(lib: &Library) -> Result<()> {
    let root = lib.root.join("live-refresh");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let first = lib.doc("hotel");
    let second = lib.doc("march");
    let id = app.upload(first).await?;
    let next = app.upload(second).await?;
    let left = app.upload(lib.doc("ledger")).await?;
    let right = app.upload(lib.doc("bicycle")).await?;
    app.wait(4, 30).await?;
    let mut blocked = second.record.clone();
    blocked["block"] = json!(true);
    let replacement = "# Hotel invoice revision";
    lib.fixtures(&[
        (first.key(), json!({"pages":1, "markdown":replacement})),
        (second.key(), blocked),
    ])?;
    let mut cli = bulk_command(&root, &lib.runtime.url, "--start").spawn()?;
    let paused = lib
        .runtime
        .blocked_ocr(cli.id().context("process stopped")?)
        .await?;
    // The writer still owns its lock. Only its post-commit notification can
    // publish the first result at this point.
    let db = app.db()?;
    expect_publication(&db, id, 1).await?;
    ensure!(app.json(&format!("/documents/{id}")).await?["content"] == replacement);
    // Unrelated maintenance must not make a ready library read-only.
    // Retiring these queued inputs cancels their obsolete backfill jobs.
    let a = app.json(&format!("/documents/{left}")).await?;
    let b = app.json(&format!("/documents/{right}")).await?;
    let response = app
        .http
        .post(format!("{}/documents/merge", app.url))
        .header("Idempotency-Key", "during-backfill")
        .json(&json!({"delete_sources":true,"sources":[
            {"id":left,"revision":a["revision"]},{"id":right,"revision":b["revision"]}]}))
        .send()
        .await?;
    ensure!(response.status() == 201);
    let merged: serde_json::Value = response.json().await?;
    ensure!(merged["pages"] == 3 && count(&db, "ocr_refresh")? == 2);
    ensure!(cli.try_wait()?.is_none() && paused.send(()).is_ok());
    ensure!(tokio::time::timeout(Duration::from_secs(15), cli.wait())
        .await??
        .success());
    expect_publication(&db, next, 1).await?;
    app.wait(3, 30).await?;
    app.audit()?;
    lib.fixtures(&[])?;
    println!("ok   committed refresh is visible while the next document is still processing");
    Ok(())
}

async fn supervised_refresh(lib: &Library) -> Result<()> {
    let root = lib.root.join("supervised");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let doc = lib.doc("hotel");
    let id = app.upload(doc).await?;
    app.wait(1, 30).await?;
    app.stop();

    // The CLI already owns the batch when Backend starts. No live server could
    // have observed the original request to start the batch.
    let mut blocked = doc.record.clone();
    blocked["block"] = json!(true);
    lib.fixtures(&[(doc.key(), blocked)])?;
    let mut cli = bulk_command(&root, &lib.runtime.url, "--start").spawn()?;
    let paused = lib
        .runtime
        .blocked_ocr(cli.id().context("process stopped")?)
        .await?;
    let app = Backend::configured(root, &lib.runtime.url, &[("LOOM_RESUME_REFRESH", "1")]).await?;
    let path = format!("/documents/{id}");
    let previous = app.json(&path).await?;
    ensure!(previous["content"] == doc.record["markdown"]);
    let db = app.db()?;
    ensure!(db.query_row(
        "SELECT state='pending' FROM ocr_refresh WHERE document_id=?",
        [id],
        |row| row.get::<_, bool>(0)
    )?);

    // Install a non-blocking response before releasing the CLI lock. Only
    // the supervisor can publish it, without a second CLI invocation.
    let replacement = "# Hotel receipt amendment";
    lib.fixtures(&[(doc.key(), json!({"pages":1, "markdown":replacement}))])?;
    cli.kill().await?;
    expect_publication(&db, id, 1).await?;
    wait_cancelled(lib, paused).await?;
    app.wait(1, 30).await?;
    let updated = app.json(&path).await?;
    ensure!(updated["content"] == replacement);
    // The same PDF can have a new transcript. A filtered search must
    // advertise the new detail version even though its snippet may differ.
    let page = app.search(json!({"q":"amendment"})).await?;
    let row = &page["documents"][0];
    ensure!(row["id"] == id && updated["revision"] == previous["revision"]);
    ensure!(
        updated["detail_revision"] != previous["detail_revision"]
            && row["detail_revision"] == updated["detail_revision"]
    );
    app.audit()?;
    lib.fixtures(&[])?;
    println!("ok   restarted Backend resumes an interrupted CLI batch automatically");
    Ok(())
}

pub(super) async fn upload_archive(lib: &Library, app: &Backend, pages: usize) -> Result<i64> {
    let mut doc = lib.doc("bicycle").clone();
    let page = app.root.join("page.pdf");
    let archive = app.root.join("archive.pdf");
    fs::write(&page, &doc.bytes)?;
    let status = tokio::process::Command::new("mutool")
        .args(["merge", "-o"])
        .arg(&archive)
        .args(std::iter::repeat_n(&page, pages))
        .kill_on_drop(true)
        .status()
        .await?;
    ensure!(status.success(), "building {pages}-page fixture failed");
    doc.bytes = fs::read(archive)?;
    doc.record["pages"] = json!(pages);
    lib.fixtures(&[(doc.key(), doc.record.clone())])?;
    app.upload(&doc).await
}

async fn resume_pdf(lib: &Library) -> Result<()> {
    let root = lib.root.join("resume-pdf");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let id = upload_archive(lib, &app, 21).await?;
    app.wait(1, 30).await?;
    let path = format!("/documents/{id}");
    let original = app.json(&path).await?;
    let db = app.db()?;

    // Both OCR requests start at page one and reuse the same crop filename.
    let stamps = [corpus::stamp([22, 50, 170])?, corpus::stamp([180, 70, 35])?];
    let texts =
        ["First 🧾", "第二"].map(|name| format!("# {name} section\n\n![stamp]({PDF_STAMP})"));
    let mut fixtures = [0, 1].map(|i| {
        let pages = 10 + i;
        (
            format!("pdf:{pages}"),
            json!({
                "pages":pages, "markdown":texts[i], "block":i==1,
                "page_corrections":[{"page":pages, "clockwise":90, "deskew":-1.25, "confidence":0.99}],
                "figures":[{"page":1,"order":0,"png":stamps[i]}]
            }),
        )
    });
    lib.fixtures(&fixtures)?;
    let mut worker = bulk_command(&root, &lib.runtime.url, "--start").spawn()?;
    let paused = lib
        .runtime
        .blocked_ocr(worker.id().context("process stopped")?)
        .await?;
    ensure!(count(&db, "ocr_refresh_parts")? == 1);
    let staged_image = || {
        db.query_row(
            "SELECT i.id FROM ocr_refresh_parts p JOIN document_images i USING(document_id)
         WHERE p.document_id=? AND p.start_page=0 AND p.end_page=10 AND p.markdown=?
           AND i.stage_page=0 AND i.src=?",
            rusqlite::params![id, texts[0], PDF_STAMP],
            |r| r.get::<_, i64>(0),
        )
    };
    let previous = staged_image()?;
    ensure!(app.json(&path).await? == original);
    ensure!(
        app.get(&format!("{path}/images/{previous}"))
            .send()
            .await?
            .status()
            == 404
    );
    app.audit()?;
    worker.kill().await?;
    wait_cancelled(lib, paused).await?;

    // A checkpoint predating page ranges must be rebuilt even if its text
    // still matches the OCR result.
    ensure!(
        Connection::open(root.join("loom.sqlite"))?.execute(
            "UPDATE ocr_refresh_parts SET version=5,page_ranges=NULL WHERE document_id=?",
            [id]
        )? == 1
    );
    let mut worker = bulk_command(&root, &lib.runtime.url, "--resume").spawn()?;
    let paused = lib
        .runtime
        .blocked_ocr(worker.id().context("process stopped")?)
        .await?;
    let staged = staged_image()?;
    ensure!(staged != previous && app.json(&path).await? == original);
    worker.kill().await?;
    wait_cancelled(lib, paused).await?;

    // Changing models between attempts must not combine a new suffix with
    // sections from the previous model. A separate CLI reads the saved choice.
    crate::settings::save(&app, &json!({"ocr":"second-ocr"})).await?;
    let mut worker = bulk_command(&root, &lib.runtime.url, "--resume").spawn()?;
    let paused = lib
        .runtime
        .blocked_ocr(worker.id().context("process stopped")?)
        .await?;
    let replaced = staged_image()?;
    ensure!(replaced != staged && app.json(&path).await? == original);
    ensure!(
        db.query_row(
            "SELECT ocr_model FROM ocr_refresh_parts WHERE document_id=? AND start_page=0",
            [id],
            |row| row.get::<_, String>(0)
        )? == "second-ocr"
    );
    worker.kill().await?;
    wait_cancelled(lib, paused).await?;

    // Reprocessing the first section would change both the text and image ID.
    fixtures[0].1["markdown"] = json!("Unexpected repeat");
    fixtures[1].1["block"] = json!(false);
    lib.fixtures(&fixtures)?;
    bulk(&root, &lib.runtime.url, "--resume").await?;
    expect_publication(&db, id, 21).await?;
    app.wait(1, 30).await?;
    let after = app.json(&path).await?;
    ensure!(after["content"] == texts.join("\n\n") && after["pages"] == 21);
    ensure!(
        after["title"] == original["title"],
        "bulk OCR changed the title"
    );
    // Both corrections are on blank sheets. The first was checkpointed
    // before interruption and the second is relative to section two.
    ensure!(
        after["page_corrections"]
            == json!([
                {"page":10,"clockwise":90,"deskew":-1.25,"confidence":0.99},
                {"page":21,"clockwise":90,"deskew":-1.25,"confidence":0.99}
            ])
    );
    let ranges = after["page_ranges"]
        .as_array()
        .context("resumed page ranges")?;
    ensure!(ranges.len() == 21);
    let split = texts[0].chars().count();
    let last = split + 2 + texts[1].chars().count();
    for (i, range) in ranges.iter().enumerate() {
        let page = i + 1;
        // Each section has one nonempty page followed by blank pages.
        let (start, end) = match page {
            1 => (0, split),
            2..=10 => (split, split),
            11 => (split + 2, last),
            _ => (last, last),
        };
        ensure!(*range == json!({"page":page,"start":start,"end":end}));
    }
    let images = after["images"].as_array().unwrap();
    ensure!(images.len() == 2 && images[0]["id"] == replaced && images[1]["id"] != replaced);
    for (i, image) in images.iter().enumerate() {
        let image_id = image["id"].as_i64().unwrap();
        ensure!(image["src"] == PDF_STAMP && image["page"] == [1, 11][i]);
        let response = app
            .get(&format!("{path}/images/{image_id}"))
            .send()
            .await?
            .error_for_status()?;
        ensure!(response.bytes().await?.as_ref() == stamps[i]);
    }
    ensure!(count(&db, "ocr_refresh_parts")? == 0 && count(&db, "document_images")? == 2);
    until("retiring pre-refresh stamps", || {
        Ok(count(&db, "pending_image_tasks")? == 0)
    })
    .await?;
    app.audit()?;
    lib.fixtures(&[])?;
    println!(
        "ok   interrupted 21-page refresh replaces legacy OCR, reuses current checkpoints and preserves image keys"
    );
    Ok(())
}

async fn many(lib: &Library) -> Result<()> {
    let doc = lib.doc("hotel");
    let mut markdown = String::from("# Figures\n");
    let mut figures = vec![];
    for order in 0..66 {
        let png = corpus::stamp([order % 65, 24, 77])?;
        let src = STAMP.replace("000_img", &format!("{order:03}_img"));
        markdown.push_str(&format!("\n![figure]({src})\n"));
        figures.push(json!({"page":1,"order":order,"png":png}));
    }
    lib.fixtures(&[(
        doc.key(),
        json!({"pages":1,"markdown":markdown,"figures":figures}),
    )])?;
    let app = Backend::start(lib.root.join("gallery"), &lib.runtime.url).await?;
    let id = app.upload(doc).await?;
    app.wait(1, 30).await?;
    let response = app.json(&format!("/documents/{id}")).await?;
    ensure!(response["images"].as_array().unwrap().len() == 66);
    ensure!(
        app.db()?.query_row(
            "SELECT count(DISTINCT sha256) FROM document_images",
            [],
            |r| r.get::<_, usize>(0)
        )? == 65
    );
    app.audit()?;
    lib.fixtures(&[])?;
    println!("ok   66 image links, 65 distinct verified files");
    Ok(())
}
