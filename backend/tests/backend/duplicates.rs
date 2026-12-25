//! Upload keys identify retries. File hashes identify the current originals,
//! while matching OCR is reviewable evidence and never discards a document.
use crate::{
    harness::{Backend, Library},
    recovery,
};
use anyhow::{ensure, Context, Result};
use reqwest::{
    multipart::{Form, Part},
    RequestBuilder, Response,
};
use serde_json::{json, Value};
use std::{fs, time::Duration};

fn upload(app: &Backend, bytes: &[u8], title: &str, key: Option<&str>) -> RequestBuilder {
    let part = Part::bytes(bytes.to_vec()).file_name(format!("{title}.pdf"));
    let form = Form::new()
        .part("file", part)
        .text("title", title.to_owned());
    let request = app
        .http
        .post(format!("{}/documents", app.url))
        .multipart(form);
    match key {
        Some(key) => request.header("Idempotency-Key", key),
        None => request,
    }
}

async fn reused(response: Response, id: i64, replay: bool) -> Result<Value> {
    ensure!(
        response.status() == 200,
        "unexpected upload status {}",
        response.status()
    );
    let header = response.headers().get("idempotency-replayed");
    ensure!(header.map(|h| h.as_bytes()) == replay.then_some(b"true".as_slice()));
    let doc: Value = response.json().await?;
    ensure!(doc["id"] == id && doc["upload_duplicate"] == true);
    Ok(doc)
}

async fn concurrent(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("duplicate-uploads"), &lib.runtime.url).await?;
    let ledger = lib.doc("ledger");
    let mut record = ledger.record.clone();
    record["block"] = json!(true);
    lib.fixtures(&[(ledger.key(), record)])?;

    // Two different names, titles and keys arrive before OCR can finish.
    let send = |name: &str| upload(&app, &ledger.bytes, name, Some(name)).send();
    let (a, b) = tokio::try_join!(send("north"), send("south"))?;
    let (created, duplicate, winner, other) = if a.status() == 201 {
        (a, b, "north", "south")
    } else {
        (b, a, "south", "north")
    };
    ensure!(created.status() == 201 && !created.headers().contains_key("idempotency-replayed"));
    let created: Value = created.json().await?;
    let id = created["id"].as_i64().context("missing upload ID")?;
    ensure!(created.get("upload_duplicate").is_none() && created["title"] == winner);
    let release = lib.runtime.blocked_ocr(app.pid()).await?;
    lib.fixtures(&[])?;
    for response in [
        duplicate,
        upload(&app, &ledger.bytes, "renamed", None).send().await?,
    ] {
        let doc = reused(response, id, false).await?;
        ensure!(doc["status"] == "processing" && doc["title"] == winner);
    }
    ensure!(
        upload(&app, &ledger.bytes, "changed", Some(other))
            .send()
            .await?
            .status()
            == 409
    );
    ensure!(release.send(()).is_ok());
    app.wait(1, 15).await?;
    let ready = reused(send(other).await?, id, true).await?;
    ensure!(ready["status"] == "ready" && ready["title"] == winner);
    ensure!(ready["duplicate_count"] == 0 && ready["duplicate_matches"] == json!([]));
    ensure!(fs::read_dir(app.root.join("originals"))?.count() == 1);
    let report = app.json("/metrics").await?;
    for name in ["ocr", "metadata"] {
        let metric = report["metrics"]
            .as_array()
            .context("metrics")?
            .iter()
            .find(|metric| metric["name"] == name)
            .context("missing upload metric")?;
        ensure!(metric["count"] == 1, "repeated work: {metric}");
    }
    app.audit()?;

    // An edit retains the first file for recovery. Only the active PDF
    // should be considered when a user uploads these bytes again.
    let path = format!("/documents/{id}");
    let edited: Value = app
        .http
        .put(format!("{}{path}/pages", app.url))
        .json(&json!({"revision":ready["revision"],"pages":[1]}))
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    ensure!(edited["id"] == id && edited["pages"] == 1);
    let current = app
        .get(&format!("{path}/file"))
        .send()
        .await?
        .error_for_status()?
        .bytes()
        .await?;
    ensure!(current.as_ref() != ledger.bytes);
    reused(
        upload(&app, &current, "edited", None).send().await?,
        id,
        false,
    )
    .await?;
    let restored = app.upload(ledger).await?;
    ensure!(restored != id);
    app.wait(2, 15).await?;

    // Different file bytes with matching OCR must create another document.
    let scan = lib.doc("bicycle");
    let text = edited["content"].as_str().context("edited OCR")?;
    lib.fixtures(&[(scan.key(), json!({"markdown":text,"pages":1,"figures":[]}))])?;
    let scanned = app.upload(scan).await?;
    app.wait(3, 15).await?;
    lib.fixtures(&[])?;
    let review = app.json("/documents?duplicates=true").await?;
    ensure!(review["total"] == 2 && review["duplicate_total"] == 2);
    let doc = app.json(&path).await?;
    ensure!(doc["duplicate_count"] == 1 && doc["duplicate_matches"][0]["id"] == scanned);
    ensure!(doc["duplicate_matches"][0]["kind"] == "text");
    app.delete(id).await?;
    ensure!(app.json("/documents").await?["duplicate_total"] == 0);
    // Neither the creation receipt nor the reuse receipt can be redirected
    // to the newly uploaded copy of the old bytes.
    for key in [winner, other] {
        ensure!(send(key).await?.status() == 410);
    }
    reused(send("new-key").await?, restored, false).await?;
    app.audit()
}

async fn imported(lib: &Library) -> Result<()> {
    let root = lib.root.join("duplicate-import");
    let export = root.join("synthetic-import");
    fs::create_dir_all(export.join("raw_documents"))?;
    let long = "Orchard Power service statement for account 72819 covering the March billing cycle with eighty five units of energy consumed";
    let variant = long.to_uppercase().replace(' ', " \n\t ");
    // Bytes and punctuation alone cannot meet the text length threshold.
    let short = format!("Paid in full {}", "-".repeat(90));
    let mut files = Vec::new();
    let mut docs = Vec::new();
    for (name, title, mime, text) in [
        ("bicycle", "Archive", "application/pdf", long),
        ("march", "Original", "application/pdf", variant.as_str()),
        ("march", "Backup", "application/pdf", long),
        ("ledger", "Two pages", "application/pdf", long),
        ("january", "Short A", "image/png", short.as_str()),
        ("hotel", "Short B", "image/jpeg", short.as_str()),
    ] {
        let id = docs.len() + 1;
        let doc = lib.doc(name);
        let path = format!("raw_documents/{id}.{}", mime.split_once('/').unwrap().1);
        fs::write(export.join(&path), &doc.bytes)?;
        files.push(json!({"path":path,"id":id,"bytes":doc.bytes.len()}));
        docs.push(
            json!({"id":id, "title":title, "content":text, "mime_type":mime,
            "page_count":doc.record["pages"],"created_date":format!("2026-03-{id:02}")}),
        );
    }
    fs::write(
        export.join("raw_documents/index.json"),
        serde_json::to_vec(&files)?,
    )?;
    fs::write(export.join("metadata.json"), b"{}")?;
    fs::write(export.join("documents.json"), serde_json::to_vec(&docs)?)?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    app.wait(docs.len(), 15).await?;
    let list = app.json("/documents?duplicates=true&sort=title").await?;
    ensure!(list["total"] == 3 && list["duplicate_total"] == 3);
    let mut matches = Vec::new();
    for row in list["documents"].as_array().context("duplicate list")? {
        let doc = app.json(&format!("/documents/{}", row["id"])).await?;
        ensure!(row["duplicate_count"] == 2 && doc["duplicate_count"] == 2);
        matches.push(json!({"title":doc["title"],"matches":doc["duplicate_matches"]}));
    }
    // File matches take precedence and sort before text even with a higher ID.
    insta::assert_json_snapshot!("matches", matches);
    let hidden = app.json("/documents?duplicates=true&ids=4,5,6").await?;
    ensure!(hidden["total"] == 0 && hidden["duplicate_total"] == 3);
    let one = app.json("/documents?duplicates=true&ids=2&limit=1").await?;
    ensure!(one["total"] == 1 && one["documents"][0]["duplicate_count"] == 2);
    let source = lib.doc("march");
    let prior = upload(&app, &source.bytes, "fresh", Some("old"))
        .send()
        .await?;
    ensure!(reused(prior, 2, false).await?["title"] == "Original");
    ensure!(fs::read_dir(root.join("originals"))?.count() == docs.len());
    app.stop();

    // Refreshes replace the artificial text with the corpus OCR. Only the
    // two byte-identical invoices now match, even after restarting Backend.
    recovery::bulk(&root, &lib.runtime.url, "--start").await?;
    let app = Backend::start(root, &lib.runtime.url).await?;
    tokio::time::timeout(Duration::from_secs(15), async {
        loop {
            let report = app.json("/metrics").await?;
            ensure!(report["refresh"]["failed"] == 0);
            if report["refresh"]["applied"] == docs.len() {
                return Ok::<_, anyhow::Error>(());
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    })
    .await??;
    app.wait(docs.len(), 15).await?;
    let list = app.json("/documents?duplicates=true").await?;
    ensure!(list["total"] == 2 && list["duplicate_total"] == 2);
    let original = app.json("/documents/2").await?;
    ensure!(original["duplicate_count"] == 1 && original["duplicate_matches"][0]["kind"] == "file");
    app.delete(2).await?;
    let list = app.json("/documents").await?;
    ensure!(list["total"] == docs.len() - 1 && list["duplicate_total"] == 0);
    ensure!(
        upload(&app, &source.bytes, "fresh", Some("old"))
            .send()
            .await?
            .status()
            == 410
    );
    reused(
        upload(&app, &source.bytes, "fresh", None).send().await?,
        3,
        false,
    )
    .await?;
    app.audit()?;
    Ok(())
}

pub async fn run(lib: &Library) -> Result<()> {
    concurrent(lib).await?;
    imported(lib).await?;
    println!("ok   upload reuse, current revisions, legacy copies and normalized OCR matches");
    Ok(())
}
