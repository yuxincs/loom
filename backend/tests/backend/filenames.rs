//! Filename ownership is observable only on disk. All document operations
//! use HTTP. Write legacy state only while the disposable service is down.
use crate::harness::{until, Backend, Library};
use anyhow::{ensure, Context, Result};
use rusqlite::Connection;
use serde_json::json;
use std::{fs, os::unix::fs::MetadataExt, path::Path};

async fn flush(app: &Backend) -> Result<()> {
    let db = app.db()?;
    until("finished filename tasks", || {
        Ok(!db
            .prepare("SELECT 1 FROM pending_files UNION ALL SELECT 1 FROM pending_file_names")?
            .exists([])?)
    })
    .await
}

async fn download(app: &Backend, id: i64, expected: &str) -> Result<Vec<u8>> {
    let response = app
        .get(&format!("/documents/{id}/file?variant=modified"))
        .send()
        .await?
        .error_for_status()?;
    let name = expected
        .bytes()
        .map(|b| format!("%{b:02X}"))
        .collect::<String>();
    ensure!(
        response.headers()["content-disposition"].to_str()?
            == format!("attachment; filename*=UTF-8''{name}"),
        "Unexpected suggested filename for {id}"
    );
    Ok(response.bytes().await?.to_vec())
}

fn name(path: &Path) -> Result<&str> {
    path.file_name()
        .and_then(|v| v.to_str())
        .context("filename")
}

pub async fn run(lib: &Library) -> Result<()> {
    let root = lib.root.join("title-paths");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let dir = root.join("modified");
    let taken = dir.join("-East- Q1-Tax-2026.png");
    fs::write(&taken, b"outside Loom")?;
    let mut ledger = lib.doc("ledger").record.clone();
    ledger["page_corrections"] = json!([{"page":1,"clockwise":90,"deskew":0.0,"confidence":0.99}]);
    lib.fixtures(&[(lib.doc("ledger").key(), ledger)])?;
    let long = "界".repeat(100);
    let titles = [
        ("march", "Café.pdf"),
        ("bicycle", "CAFE\u{301}.PDF.PDF"),
        ("ledger", "Café"),
        ("january", "../East: Q1\\Tax/2026.png"),
        ("hotel", long.as_str()),
    ];
    let mut ids = Vec::new();
    for (key, title) in titles {
        let mut doc = lib.doc(key).clone();
        doc.title = title.to_owned();
        ids.push(app.upload(&doc).await?);
    }
    let [first, second, third, png, jpeg] = ids[..] else {
        anyhow::bail!("fixture count")
    };
    app.wait(5, 15).await?;
    flush(&app).await?;
    ensure!(name(&app.modified_file(first)?)? == "Café.pdf");
    let decomposed = "CAFE\u{301}";
    ensure!(name(&app.modified_file(second)?)? == format!("{decomposed} (2).pdf"));
    let corrected = app.modified_file(third)?;
    ensure!(name(&corrected)? == "Café (3).pdf" && corrected.symlink_metadata()?.is_file());
    let inode = corrected.metadata()?.ino();
    ensure!(name(&app.modified_file(png)?)? == "-East- Q1-Tax-2026 (2).png");
    ensure!(fs::read(&taken)? == b"outside Loom");
    fs::remove_file(taken)?;
    let bounded = format!("{}.jpg", "界".repeat(80));
    ensure!(name(&app.modified_file(jpeg)?)? == bounded);
    ensure!(download(&app, jpeg, &bounded).await? == lib.doc("hotel").bytes);
    ensure!(download(&app, png, "-East- Q1-Tax-2026.png").await? == lib.doc("january").bytes);
    ensure!(
        download(&app, second, &format!("{decomposed}.pdf")).await? == lib.doc("bicycle").bytes
    );
    for (id, (key, title)) in ids.iter().zip(titles) {
        ensure!(app.json(&format!("/documents/{id}")).await?["title"] == title);
        if *id != third {
            let file = app.modified_file(*id)?;
            ensure!(file.is_symlink() && fs::read(file)? == lib.doc(key).bytes);
        }
    }
    // Start the same library in the old ID.ext layout. A title migration
    // must reuse the existing corrected PDF, without running OCR.
    let files = ids
        .iter()
        .map(|id| app.modified_file(*id))
        .collect::<Result<Vec<_>>>()?;
    app.stop();
    for (id, file) in ids.iter().zip(files) {
        let ext = file.extension().context("extension")?.to_str().unwrap();
        fs::rename(&file, dir.join(format!("{id}.{ext}")))?;
    }
    {
        let db = Connection::open(root.join("loom.sqlite"))?;
        db.execute_batch(
            "DROP TRIGGER files_change; DROP TRIGGER files_delete;
                          DROP TABLE modified_files; DROP TABLE pending_file_names;",
        )?;
    }
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    flush(&app).await?;
    ensure!(
        fs::read_dir(&dir)?.count() == 5 && app.modified_file(third)?.metadata()?.ino() == inode
    );
    ensure!(app.modified_file(third)? == corrected);
    for id in &ids {
        let old = dir.join(format!("{id}.pdf"));
        ensure!(!old.exists() && !old.is_symlink());
    }
    // The first name is available again. Never retain an unnecessary
    // suffix or accidentally point to another document in the same group.
    app.delete(first).await?;
    flush(&app).await?;
    let remaining = app.modified_file(second)?;
    ensure!(name(&remaining)? == format!("{decomposed}.pdf"));
    ensure!(fs::read(&remaining)? == lib.doc("bicycle").bytes);
    let promoted = app.modified_file(third)?;
    ensure!(name(&promoted)? == "Café (2).pdf" && promoted.metadata()?.ino() == inode);
    ensure!(!corrected.exists());
    // Replace a custom title, keeping the same source and correction map.
    let response = app
        .http
        .post(format!("{}/documents/{third}/reprocess", app.url))
        .send()
        .await?;
    ensure!(response.status() == 202);
    let db = app.db()?;
    until("regenerated title", || {
        Ok(db
            .prepare("SELECT 1 FROM ocr_refresh WHERE document_id=? AND state='applied'")?
            .exists([third])?)
    })
    .await?;
    app.wait(4, 15).await?;
    flush(&app).await?;
    let updated = app.json(&format!("/documents/{third}")).await?;
    let title = updated["title"].as_str().context("updated title")?;
    let renamed = app.modified_file(third)?;
    ensure!(title != "Café" && name(&renamed)? == format!("{title}.pdf"));
    ensure!(!promoted.exists() && renamed.metadata()?.ino() == inode);
    ensure!(download(&app, third, &format!("{title}.pdf")).await? == fs::read(&renamed)?);
    lib.fixtures(&[])?;
    drop(db);
    app.stop();

    // Interruption after publishing under a claimed name but before
    // acknowledging it. Recovery must remove only this document's paths.
    let orphan = dir.join("Interrupted.pdf");
    let untouched = dir.join("Unmanaged.pdf");
    fs::hard_link(&renamed, &orphan)?;
    fs::write(&untouched, b"unmanaged")?;
    let db = Connection::open(root.join("loom.sqlite"))?;
    db.execute("INSERT INTO pending_files(document_id) VALUES(?)", [third])?;
    db.execute(
        "INSERT INTO pending_file_names(document_id,name,name_key,base_key)
                VALUES(?,'Interrupted.pdf','interrupted.pdf','interrupted.pdf')",
        [third],
    )?;
    drop(db);
    let app = Backend::start(root, &lib.runtime.url).await?;
    flush(&app).await?;
    ensure!(!orphan.exists() && fs::read(untouched)? == b"unmanaged");
    ensure!(app.modified_file(third)? == renamed && renamed.metadata()?.ino() == inode);
    ensure!(fs::read_dir(&dir)?.count() == 5);
    app.audit()?;
    println!(
        "ok   title filenames, Unicode collisions, link promotion, migration and rename recovery"
    );
    Ok(())
}
