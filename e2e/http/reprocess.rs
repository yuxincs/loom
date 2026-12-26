//! Keep the last published document readable while a new OCR result is pending.
use super::collections;
use super::recovery;
use crate::{
    corpus::{self, PDF_STAMP},
    harness::{until, Backend, Library},
};
use anyhow::{ensure, Context, Result};
use reqwest::RequestBuilder;
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{fs::File, time::Duration};
use tokio::time::{sleep, timeout, Instant};

fn request(app: &Backend, id: i64) -> RequestBuilder {
    app.http
        .post(format!("{}/documents/{id}/reprocess", app.url))
}

async fn accepted(request: RequestBuilder) -> Result<Value> {
    let response = request.send().await?;
    let status = response.status();
    let doc = response.json::<Value>().await?;
    ensure!(
        status == 202,
        "expected accepted reprocess, got {status}: {doc}"
    );
    Ok(doc)
}

// Waiting for indexed chunks alone would succeed on the previous generation.
pub(super) async fn settled(app: &Backend, id: i64) -> Result<Value> {
    let deadline = Instant::now() + Duration::from_secs(15);
    loop {
        let doc = app.json(&format!("/documents/{id}")).await?;
        if doc["status"] != "processing" && doc.get("processing_stage").is_none() {
            return Ok(doc);
        }
        ensure!(Instant::now() < deadline, "reprocess timed out: {doc}");
        sleep(Duration::from_millis(50)).await;
    }
}

async fn counts(app: &Backend, expected: usize) -> Result<()> {
    let report = app.json("/metrics").await?;
    for name in ["ocr", "metadata"] {
        let metric = report["metrics"]
            .as_array()
            .context("metrics")?
            .iter()
            .find(|metric| metric["name"] == name)
            .context("missing reprocess metric")?;
        ensure!(
            metric["count"] == expected,
            "expected {expected} for {metric}"
        );
    }
    Ok(())
}

pub async fn run(lib: &Library) -> Result<()> {
    let root = lib.root.join("reprocess");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let original = lib.doc("march");
    let id = app.upload(original).await?;
    app.wait(1, 15).await?;
    let bills = collections::save(&app, None, "Bills", "electricity").await?;
    let workshop = collections::save(&app, None, "Repairs", "bike").await?;
    collections::members(&app, bills, &[id]).await?;
    collections::members(&app, workshop, &[]).await?;
    let path = format!("/documents/{id}");
    let file = format!("{path}/file");
    let old = app.json(&path).await?;
    let revision = old["revision"].as_str().context("original revision")?;
    let previous_image = format!("{path}/images/{}", old["images"][0]["id"]);
    ensure!(old["title"] == original.title);
    ensure!(request(&app, 9999).send().await?.status() == 404);
    ensure!(
        request(&app, id)
            .query(&[("revision", "stale")])
            .send()
            .await?
            .status()
            == 409
    );
    counts(&app, 1).await?;

    // Return another transcript and stamp for the exact same PDF bytes.
    let calls = || lib.runtime.embeddings.calls.lock().unwrap().len();
    let initial = calls();
    let mut changed = lib.doc("bicycle").record.clone();
    changed["page_corrections"] = json!([{"page":1,"clockwise":90,"deskew":0.0,"confidence":0.99}]);
    changed["block"] = json!(true);
    lib.fixtures(&[(original.key(), changed.clone())])?;

    // Simulate another refresh writer. Accept and coalesce requests both
    // while waiting for the lock and while the actual OCR call is in flight.
    let writer = File::options()
        .create(true)
        .append(true)
        .open(root.join("refresh.lock"))?;
    writer.lock()?;
    let queued = accepted(request(&app, id).query(&[("revision", revision)])).await?;
    ensure!(accepted(request(&app, id)).await? == queued);
    drop(writer);
    let release = lib.runtime.blocked_ocr(app.pid()).await?;
    let again = accepted(request(&app, id)).await?;
    let mut pending = old.clone();
    pending["processing_stage"] = json!("ocr");
    app.expect_detail_change(&mut pending).await?;
    ensure!(queued == pending && again == pending && app.json(&path).await? == pending);
    let list = app.search(json!({"q":"Meter"})).await?;
    ensure!(list["total"] == 1 && list["documents"][0]["processing_stage"] == "ocr");
    ensure!(app.get(&previous_image).send().await?.status() == 200);
    ensure!(app.get(&file).send().await?.bytes().await?.as_ref() == original.bytes);
    ensure!(calls() == initial);
    counts(&app, 1).await?;
    lib.fixtures(&[])?;
    ensure!(release.send(()).is_ok());

    let revised = settled(&app, id).await?;
    app.wait(1, 15).await?;
    ensure!(revised["status"] == "ready" && revised.get("reprocess_failed").is_none());
    ensure!(
        revised["title"] == "Juniper Bicycle Workshop" && revised["content"] == changed["markdown"]
    );
    ensure!(revised["page_corrections"] == changed["page_corrections"]);
    ensure!(revised["revision"] != revision && revised["pages"] == 1);
    ensure!(
        request(&app, id)
            .query(&[("revision", revision)])
            .send()
            .await?
            .status()
            == 409
    );
    ensure!(app.get(&file).send().await?.bytes().await?.as_ref() == original.bytes);
    ensure!(app.get(&previous_image).send().await?.status() == 404);
    let stamp = format!("{path}/images/{}", revised["images"][0]["id"]);
    let png: Vec<u8> = serde_json::from_value(changed["figures"][0]["png"].clone())?;
    ensure!(app.get(&stamp).send().await?.bytes().await?.as_ref() == png);
    ensure!(app.search(json!({"q":"Meter"})).await?["total"] == 0);
    ensure!(app.search(json!({"q":"VIOLET"})).await?["total"] == 1);
    collections::members(&app, bills, &[]).await?;
    collections::members(&app, workshop, &[id]).await?;
    ensure!(calls() == initial + 1);
    counts(&app, 2).await?;

    // A malformed response must leave the published title, OCR, corrections,
    // crop IDs, search passages and memberships intact.
    let mut invalid = original.record.clone();
    invalid["page_ranges"] = json!([{"page":1,"start":0,"end":99999}]);
    lib.fixtures(&[(original.key(), invalid)])?;
    accepted(request(&app, id)).await?;
    let mut expected = revised.clone();
    expected["reprocess_failed"] = json!(true);
    let failed = settled(&app, id).await?;
    app.expect_detail_change(&mut expected).await?;
    ensure!(failed == expected);
    ensure!(app.get(&stamp).send().await?.bytes().await?.as_ref() == png);
    ensure!(app.search(json!({"q":"VIOLET"})).await?["total"] == 1);
    ensure!(calls() == initial + 1);
    counts(&app, 2).await?;

    // Crash the suite's own Backend mid-retry. Restarting should resume the
    // request without a third click, and identical inputs need no new vectors.
    lib.fixtures(&[(original.key(), changed.clone())])?;
    accepted(request(&app, id)).await?;
    let mut paused = lib.runtime.blocked_ocr(app.pid()).await?;
    app.stop();
    timeout(Duration::from_secs(3), paused.closed()).await?;
    changed["block"] = json!(false);
    lib.fixtures(&[(original.key(), changed)])?;
    let app = Backend::start(root, &lib.runtime.url).await?;
    let retried = settled(&app, id).await?;
    ensure!(retried["content"] == revised["content"] && retried["title"] == revised["title"]);
    ensure!(retried["status"] == "ready" && retried.get("reprocess_failed").is_none());
    app.wait(1, 15).await?;
    collections::members(&app, workshop, &[id]).await?;
    ensure!(calls() == initial + 1);
    counts(&app, 3).await?;
    lib.fixtures(&[])?;
    partial_change(lib, &app).await?;
    failed_upload(lib, &app).await?;
    until("cleanup after reprocessing", || Ok(app.audit().is_ok())).await?;
    println!("ok   reprocessing, preserved results, restart, vector reuse and failed upload retry");
    app.stop();
    promote_bulk(lib).await?;
    retry_sections(lib).await?;
    raster_fallback(lib).await
}

async fn promote_bulk(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("promote-bulk"), &lib.runtime.url).await?;
    let id = recovery::upload_archive(lib, &app, 41).await?;
    let ordinary = lib.doc("march");
    let urgent = lib.doc("hotel");
    let second = app.upload(ordinary).await?;
    let third = app.upload(urgent).await?;
    app.wait(3, 15).await?;
    let path = format!("/documents/{id}");
    let old = app.json(&path).await?;

    // The real splitter yields 20 + 10 + 11 pages. The assembled transcript's
    // first heading is in the middle, unlike either end section's own title.
    let title = "Birch Creek equipment register";
    let texts = [
        "Delivery cover sheet".to_owned(),
        format!("# {title}"),
        "# Inventory appendix".to_owned(),
    ]
    .map(|text| format!("{text}\n\n![stamp]({PDF_STAMP})"));
    let stamps = [
        corpus::stamp([11, 67, 120])?,
        corpus::stamp([27, 122, 51])?,
        corpus::stamp([167, 43, 79])?,
    ];
    let waiting = [
        (
            ordinary.key(),
            json!({"pages":1,"markdown":"# Routine reading","block":true}),
        ),
        (
            urgent.key(),
            json!({"pages":1,"markdown":"# Priority receipt"}),
        ),
    ];
    let mut fixtures = waiting.to_vec();
    for (i, pages) in [20, 10, 11].into_iter().enumerate() {
        fixtures.push((
            format!("pdf:{pages}"),
            json!({
                "pages":pages, "markdown":texts[i], "block":i==2,
                "figures":[{"page":1,"order":0,"png":stamps[i]}]
            }),
        ));
    }
    lib.fixtures(&fixtures)?;
    let db = app.db()?;
    let promote = async {
        let (writer, last_section) = lib.runtime.next_ocr().await?;
        ensure!(writer != app.pid());
        // The first two crops are still private. Their exact IDs must
        // survive promotion and become public when the last section commits.
        let staged = db
            .prepare(
                "SELECT id FROM document_images WHERE document_id=? AND stage_page IS NOT NULL
             ORDER BY stage_page",
            )?
            .query_map([id], |row| row.get::<_, i64>(0))?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        ensure!(staged.len() == 2 && app.json(&path).await? == old);
        let active = accepted(request(&app, id)).await?;
        ensure!(active["processing_stage"] == "ocr" && active["images"] == old["images"]);
        ensure!(active["content"] == old["content"] && active["title"] == old["title"]);
        ensure!(accepted(request(&app, third)).await?["processing_stage"] == "ocr");
        // No second OCR pass can reproduce these sections after this point.
        lib.fixtures(&waiting)?;
        ensure!(last_section.send(()).is_ok());

        let ordinary_started = lib.runtime.blocked_ocr(writer).await?;
        // The third upload must have jumped ahead of the second. If it
        // runs after this gate it will receive its old hotel transcript.
        lib.fixtures(&[])?;
        ensure!(ordinary_started.send(()).is_ok());
        Ok::<_, anyhow::Error>(staged)
    };
    let (_, staged) = tokio::try_join!(
        recovery::bulk(&app.root, &lib.runtime.url, "--start"),
        promote
    )?;
    recovery::expect_publication(&db, second, 1).await?;
    let revised = settled(&app, id).await?;
    let priority = settled(&app, third).await?;
    app.wait(3, 15).await?;
    ensure!(revised["title"] == title && revised["content"] == texts.join("\n\n"));
    ensure!(revised["pages"] == 41 && revised.get("reprocess_failed").is_none());
    let images = revised["images"].as_array().context("archive figures")?;
    ensure!(images.len() == 3 && images[0]["id"] == staged[0] && images[1]["id"] == staged[1]);
    for (i, image) in images.iter().enumerate() {
        ensure!(image["page"] == [1, 21, 31][i] && image["src"] == PDF_STAMP);
        let url = format!("{path}/images/{}", image["id"]);
        let bytes = app
            .get(&url)
            .send()
            .await?
            .error_for_status()?
            .bytes()
            .await?;
        ensure!(bytes.as_ref() == stamps[i]);
    }
    ensure!(priority["title"] == "Priority receipt");
    let routine = app.json(&format!("/documents/{second}")).await?;
    ensure!(routine["title"] == ordinary.title && routine["content"] == "# Routine reading");
    counts(&app, 6).await?;
    until("cleanup after bulk promotion", || Ok(app.audit().is_ok())).await?;
    println!("ok   bulk request promotion, assembled title, staged images and queue priority");
    Ok(())
}

async fn retry_sections(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("retry-sections"), &lib.runtime.url).await?;
    let id = recovery::upload_archive(lib, &app, 21).await?;
    app.wait(1, 15).await?;
    let path = format!("/documents/{id}");
    let mut old = app.json(&path).await?;
    let published = format!("{path}/images/{}", old["images"][0]["id"]);
    let prefix = format!("Archive cover 🗂\n\n![seal]({PDF_STAMP})");
    let png = corpus::stamp([41, 95, 156])?;
    // The second section reports just one range for eleven pages.
    lib.fixtures(&[
        (
            "pdf:10".into(),
            json!({"pages":10,"markdown":prefix,
            "figures":[{"page":1,"order":0,"png":png}]}),
        ),
        (
            "pdf:11".into(),
            json!({"pages":11,"markdown":"Bad map",
            "page_ranges":[{"page":1,"start":0,"end":7}]}),
        ),
    ])?;
    accepted(request(&app, id)).await?;
    old["reprocess_failed"] = json!(true);
    let failed = settled(&app, id).await?;
    app.expect_detail_change(&mut old).await?;
    ensure!(failed == old);
    counts(&app, 1).await?;
    let staged: i64 = app.db()?.query_row(
        "SELECT i.id FROM ocr_refresh_parts p JOIN document_images i USING(document_id)
         WHERE p.document_id=? AND p.start_page=0 AND p.end_page=10 AND i.stage_page=0",
        [id],
        |row| row.get(0),
    )?;
    let hidden = format!("{path}/images/{staged}");
    ensure!(app.get(&hidden).send().await?.status() == 404);
    ensure!(app.get(&published).send().await?.status() == 200);

    // A new pass over the prefix would replace both its text and its crop.
    let tail = "# Recovered inventory";
    lib.fixtures(&[
        (
            "pdf:10".into(),
            json!({"pages":10,"markdown":"Unexpected repeat"}),
        ),
        ("pdf:11".into(), json!({"pages":11,"markdown":tail})),
    ])?;
    accepted(request(&app, id)).await?;
    let done = settled(&app, id).await?;
    app.wait(1, 15).await?;
    ensure!(done.get("reprocess_failed").is_none() && done["title"] == "Recovered inventory");
    ensure!(done["content"] == format!("{prefix}\n\n{tail}"));
    ensure!(done["page_ranges"][10]["start"] == prefix.chars().count() + 2);
    ensure!(done["images"][0]["id"] == staged);
    ensure!(app.get(&hidden).send().await?.bytes().await?.as_ref() == png);
    ensure!(app.get(&published).send().await?.status() == 404);
    counts(&app, 2).await?;
    until("retiring replaced images", || Ok(app.audit().is_ok())).await?;
    lib.fixtures(&[])?;
    println!("ok   manual retry publishes the retained PDF prefix and its private images");
    Ok(())
}

async fn raster_fallback(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("raster-fallback"), &lib.runtime.url).await?;
    // Give this PDF a distinct digest so its initial OCR record can be removed.
    let mut pdf = lib.doc("march").clone();
    pdf.bytes.push(b'\n');
    lib.fixtures(&[(pdf.key(), pdf.record.clone())])?;
    let id = app.upload(&pdf).await?;
    app.wait(1, 15).await?;
    let source = app.root.join("source.pdf");
    std::fs::write(&source, &pdf.bytes)?;
    let output = tokio::process::Command::new("mutool")
        .env("LC_ALL", "C")
        .args([
            "draw", "-q", "-F", "png", "-c", "rgb", "-o", "-", "-b", "CropBox", "-r", "120", "-w",
            "1667", "-h", "1667",
        ])
        .arg(&source)
        .arg("1")
        .kill_on_drop(true)
        .output()
        .await?;
    ensure!(
        output.status.success() && image::guess_format(&output.stdout)? == image::ImageFormat::Png
    );
    // Only the compact raster has a matching record. Both the original PDF
    // and the 216 dpi image now get 422 from the deterministic OCR worker.
    let key = format!("{:x}", Sha256::digest(&output.stdout));
    let text = "# Recovered statement\n\nClosing balance 127.63 USD";
    lib.fixtures(&[(key, json!({"pages":1,"markdown":text}))])?;
    accepted(request(&app, id)).await?;
    let done = settled(&app, id).await?;
    app.wait(1, 15).await?;
    ensure!(done["title"] == "Recovered statement" && done["content"] == text);
    ensure!(done["page_ranges"] == json!([{"page":1,"start":0,"end":text.chars().count()}]));
    ensure!(done["mime"] == "application/pdf" && done.get("reprocess_failed").is_none());
    let file = app.get(&format!("/documents/{id}/file")).send().await?;
    ensure!(file.bytes().await?.as_ref() == pdf.bytes);
    counts(&app, 2).await?;
    until("retiring the original stamp", || Ok(app.audit().is_ok())).await?;
    lib.fixtures(&[])?;
    println!("ok   single-page recovery at 120 dpi preserves the original PDF");
    Ok(())
}

async fn partial_change(lib: &Library, app: &Backend) -> Result<()> {
    let ledger = lib.doc("ledger");
    let id = app.upload(ledger).await?;
    app.wait(2, 15).await?;
    let before = settled(app, id).await?;
    ensure!(app.json("/documents").await?["total_chunks"] == 3);
    // Only the final passage changes. Keep the page offsets and row lengths.
    let mut updated = ledger.record.clone();
    let text = updated["markdown"]
        .as_str()
        .context("ledger")?
        .replace("Rain gauge", "Rain meter");
    updated["markdown"] = json!(text);
    lib.fixtures(&[(ledger.key(), updated)])?;
    let calls = lib.runtime.embeddings.calls.lock().unwrap().len();
    accepted(request(app, id)).await?;
    let after = settled(app, id).await?;
    app.wait(2, 15).await?;
    ensure!(after["content"] == text && after["page_ranges"] == before["page_ranges"]);
    ensure!(app.json("/documents").await?["total_chunks"] == 3);
    ensure!(lib.runtime.embeddings.calls.lock().unwrap().len() == calls + 1);
    counts(app, 5).await?;
    lib.fixtures(&[])
}

async fn failed_upload(lib: &Library, app: &Backend) -> Result<()> {
    let scan = lib.doc("january");
    // Force a terminal 422 from the fixture, bypassing transient retry timers.
    lib.fixtures(&[(scan.key(), json!({"pages":0,"markdown":""}))])?;
    let id = app.upload(scan).await?;
    let failed = settled(app, id).await?;
    ensure!(failed["status"] == "failed" && failed["original"] == true);
    let mut valid = scan.record.clone();
    valid["block"] = json!(true);
    lib.fixtures(&[(scan.key(), valid)])?;
    let pending = accepted(request(app, id)).await?;
    let release = lib.runtime.blocked_ocr(app.pid()).await?;
    ensure!(pending["status"] == "processing" && pending["processing_stage"] == "ocr");
    lib.fixtures(&[])?;
    ensure!(release.send(()).is_ok());
    let current = settled(app, id).await?;
    app.wait(3, 15).await?;
    ensure!(current["id"] == id && current["content"] == scan.record["markdown"]);
    ensure!(current["status"] == "ready" && current.get("reprocess_failed").is_none());
    counts(app, 6).await?;
    Ok(())
}
