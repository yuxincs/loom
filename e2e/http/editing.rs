//! Check page identity across the PDF, transcript, inline figures and search.
use super::collections;
use crate::harness::{until, Backend, Library};
use anyhow::{ensure, Context, Result};
use reqwest::RequestBuilder;
use serde_json::{json, Value};
use std::{collections::BTreeSet, fs};

pub(super) async fn request(req: RequestBuilder, expected: u16) -> Result<Value> {
    let response = req.send().await?;
    let status = response.status().as_u16();
    let body: Value = response.json().await?;
    ensure!(
        status == expected,
        "expected HTTP {expected}, got {status}: {body}"
    );
    Ok(body)
}

async fn bytes(app: &Backend, doc: &Value, path: &str) -> Result<Vec<u8>> {
    let url = format!("/documents/{}/{path}", doc["id"]);
    Ok(app
        .get(&url)
        .send()
        .await?
        .error_for_status()?
        .bytes()
        .await?
        .to_vec())
}

pub(super) fn text(doc: &Value, page: usize) -> Result<String> {
    let range = &doc["page_ranges"][page - 1];
    let start = range["start"].as_u64().context("page start")? as usize;
    let end = range["end"].as_u64().context("page end")? as usize;
    ensure!(range["page"] == page && start <= end);
    let body = doc["content"].as_str().context("transcript")?;
    ensure!(end <= body.chars().count());
    Ok(body.chars().skip(start).take(end - start).collect())
}

async fn pages(app: &Backend, doc: &Value, expected: &[(&Value, usize)]) -> Result<()> {
    ensure!(doc["mime"] == "application/pdf" && doc["pages"] == expected.len());
    ensure!(doc["page_ranges"].as_array().context("page ranges")?.len() == expected.len());
    ensure!(bytes(app, doc, "file").await?.starts_with(b"%PDF-"));
    let images = doc["images"].as_array().context("images")?;
    let mut count = 0;
    for (index, &(source, from)) in expected.iter().enumerate() {
        let to = index + 1;
        ensure!(
            text(doc, to)? == text(source, from)?,
            "wrong text on page {to}"
        );
        let preview = |n| format!("thumbnail?page={n}&width=192");
        let rendered = bytes(app, doc, &preview(to)).await?;
        if source["mime"] == "application/pdf" {
            // Compare the rendered sheets, independent of the OCR response.
            ensure!(
                rendered == bytes(app, source, &preview(from)).await?,
                "wrong PDF page {to}"
            );
        } else {
            image::load_from_memory(&rendered)?;
        }
        for original in source["images"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|i| i["page"] == from)
        {
            let crop = images.get(count).context("lost crop")?;
            ensure!(crop["page"] == to && crop["src"] == original["src"]);
            // March and bicycle use exactly the same src but different PNGs.
            let path = |image: &Value| format!("images/{}", image["id"]);
            ensure!(
                bytes(app, doc, &path(crop)).await? == bytes(app, source, &path(original)).await?
            );
            count += 1;
        }
    }
    ensure!(count == images.len(), "retained a crop from a removed page");
    Ok(())
}

// Only the fixture sees the actual embedding requests. Compare those calls
// with the distinct inputs absent from this library before each edit.
struct Index {
    inputs: BTreeSet<String>,
    calls: usize,
}

impl Index {
    fn capture(app: &Backend, lib: &Library) -> Result<Self> {
        let db = app.db()?;
        ensure!(
            !db.query_row(
                "SELECT EXISTS(SELECT 1 FROM previous_chunks) OR EXISTS(
                    SELECT 1 FROM document_chunks c JOIN documents d ON d.id=c.document_id
                    WHERE substr(d.title||char(10)||d.content,c.start_char+1,c.end_char-c.start_char)<>c.text)",
                [],
                |row| row.get::<_, bool>(0),
            )?,
            "stale passages after PDF edit"
        );
        let inputs = db
            .prepare("SELECT context||text FROM document_chunks WHERE vector IS NOT NULL")?
            .query_map([], |row| row.get(0))?
            .collect::<rusqlite::Result<_>>()?;
        Ok(Self {
            inputs,
            calls: lib.runtime.embeddings.calls.lock().unwrap().len(),
        })
    }

    async fn check(&mut self, app: &Backend, lib: &Library) -> Result<usize> {
        app.wait(lib.docs.len() + 1, 15).await?;
        let after = Self::capture(app, lib)?;
        let expected: Vec<_> = after.inputs.difference(&self.inputs).cloned().collect();
        let mut actual = lib.runtime.embeddings.calls.lock().unwrap()[self.calls..].to_vec();
        actual.sort();
        ensure!(
            actual == expected,
            "redundant or missing passage embeddings"
        );
        *self = after;
        Ok(actual.len())
    }
}

pub async fn run(lib: &Library) -> Result<()> {
    let app = Backend::start(lib.root.join("editing"), &lib.runtime.url).await?;
    // Combining characters and a surrogate pair distinguish code points from
    // byte and UTF-16 offsets when the first sheet moves.
    let bike = lib.doc("bicycle");
    let mut record = bike.record.clone();
    record["markdown"] = json!(format!(
        "{}\n\nCafe\u{301} 🚲",
        record["markdown"].as_str().unwrap()
    ));
    lib.fixtures(&[(bike.key(), record)])?;
    let mut ids = Vec::new();
    for doc in &lib.docs {
        ids.push(app.upload(doc).await?);
    }
    app.wait(ids.len(), 15).await?;
    lib.fixtures(&[])?;
    let bills = collections::save(&app, None, "Bills", "electricity").await?;
    collections::members(&app, bills, &ids[..2]).await?;
    let mut originals = Vec::new();
    for id in &ids {
        originals.push(app.json(&format!("/documents/{id}")).await?);
    }
    let [january, march, bicycle, hotel, ledger] = originals.as_slice() else {
        anyhow::bail!("expected five fixture documents");
    };
    let source = |d: &Value| json!({"id": d["id"], "revision": d["revision"]});
    let merge = |key: &str, sources: Value| {
        app.http
            .post(format!("{}/documents/merge", app.url))
            .header("Idempotency-Key", key)
            .json(&json!({"sources":sources}))
    };
    let sources = json!([
        source(bicycle),
        source(march),
        source(ledger),
        source(january),
        source(hotel)
    ]);
    request(merge("single", json!([source(bicycle)])), 400).await?;
    request(
        merge("duplicate", json!([source(march), source(march)])),
        400,
    )
    .await?;
    let mut index = Index::capture(&app, lib)?;
    let merged = request(merge("combined", sources.clone()), 201).await?;
    let id = merged["id"].as_i64().context("merged ID")?;
    let first_file = bytes(&app, &merged, "file").await?;
    let merged_output = app.published_file(id).await?;
    ensure!(merged_output.is_symlink() && fs::read(&merged_output)? == first_file);
    ensure!(!ids.contains(&id) && !merged["revision"].is_null());
    ensure!(index.check(&app, lib).await? > 0);
    collections::members(&app, bills, &[ids[0], ids[1], id]).await?;
    pages(
        &app,
        &merged,
        &[
            (bicycle, 1),
            (march, 1),
            (ledger, 1),
            (ledger, 2),
            (january, 1),
            (hotel, 1),
        ],
    )
    .await?;
    let replay = request(merge("combined", sources), 200).await?;
    ensure!(replay["id"] == id && replay["revision"] == merged["revision"]);
    request(
        merge("combined", json!([source(march), source(bicycle)])),
        409,
    )
    .await?;

    let manual = collections::save(&app, None, "Receipts", "").await?;
    ensure!(
        app.http
            .put(format!("{}/collections/{manual}/documents/{id}", app.url))
            .send()
            .await?
            .status()
            == 204
    );
    let edit = |doc: &Value, order: Value| {
        app.http
            .put(format!("{}/documents/{id}/pages", app.url))
            .json(&json!({"revision":doc["revision"],"pages":order}))
    };
    for order in [json!([]), json!([1, 1]), json!([0]), json!([7])] {
        request(edit(&merged, order), 400).await?;
    }
    let unchanged = request(edit(&merged, json!([1, 2, 3, 4, 5, 6])), 200).await?;
    ensure!(unchanged["revision"] == merged["revision"]);
    let moved = request(edit(&merged, json!([2, 1, 4, 3, 6, 5])), 200).await?;
    ensure!(moved["id"] == id && moved["revision"] != merged["revision"]);
    let moved_output = app.published_file(id).await?;
    ensure!(moved_output == app.root.join("modified/Orchard Power Invoice.pdf"));
    ensure!(moved_output.symlink_metadata()?.is_file());
    ensure!(fs::read(&moved_output)? == bytes(&app, &moved, "file?variant=modified").await?);
    ensure!(!merged_output.is_symlink() && !merged_output.exists());
    index.check(&app, lib).await?;
    pages(
        &app,
        &moved,
        &[
            (march, 1),
            (bicycle, 1),
            (ledger, 2),
            (ledger, 1),
            (hotel, 1),
            (january, 1),
        ],
    )
    .await?;
    request(edit(&merged, json!([2])), 409).await?;
    request(merge("stale", json!([source(&merged), source(march)])), 409).await?;

    let kept = request(edit(&moved, json!([2])), 200).await?;
    ensure!(kept["id"] == id && kept["revision"] != moved["revision"]);
    ensure!(kept["content"] == bicycle["content"]);
    ensure!(
        index.check(&app, lib).await? == 0,
        "the retained page is already indexed"
    );
    pages(&app, &kept, &[(bicycle, 1)]).await?;
    ensure!(kept["images"][0]["id"] == merged["images"][0]["id"]);
    for resource in ["thumbnail", "file"] {
        let old = moved["revision"].as_str().unwrap();
        request(
            app.get(&format!("/documents/{id}/{resource}?revision={old}")),
            409,
        )
        .await?;
    }
    let current = kept["revision"].as_str().unwrap();
    ensure!(
        bytes(&app, &kept, &format!("file?revision={current}")).await?
            == bytes(&app, &kept, "file").await?
    );
    let original: String = app.db()?.query_row(
        "SELECT original_path FROM edited_documents WHERE document_id=?",
        [id],
        |r| r.get(0),
    )?;
    ensure!(fs::metadata(&original)?.permissions().readonly());
    ensure!(fs::read(original)? == first_file);
    ensure!(
        kept["modified"] == true && moved["modified"] == true && merged.get("modified").is_none()
    );
    ensure!(bytes(&app, &kept, "file?variant=original").await? == first_file);
    let current_file = bytes(&app, &kept, "file?variant=modified").await?;
    ensure!(current_file != first_file && current_file == bytes(&app, &kept, "file").await?);
    let output = app.published_file(id).await?;
    ensure!(!moved_output.exists() && !moved_output.is_symlink());
    ensure!(output.symlink_metadata()?.is_file() && fs::read(&output)? == current_file);
    // The five uploads and the initial merged PDF each keep one original.
    files(&app, lib.docs.len() + 1, 1)?;
    collections::members(&app, manual, &[id]).await?;
    collections::members(&app, bills, &ids[..2]).await?;
    let results = app
        .search(json!({"q":"Orchard", "ids":id.to_string()}))
        .await?;
    ensure!(results["total"] == 0);
    for (doc, original) in lib.docs.iter().zip(&originals) {
        let mut expected = original.clone();
        if original["id"] == bicycle["id"] {
            // Keeping only the bicycle sheet creates a text match without
            // changing the source document's file revision or bytes.
            expected["duplicate_count"] = json!(1);
            expected["duplicate_matches"] = json!([{
                "id":id, "title":kept["title"], "date":kept["date"], "kind":"text"
            }]);
            ensure!(kept["duplicate_matches"][0]["id"] == original["id"]);
            app.expect_detail_change(&mut expected).await?;
        }
        ensure!(app.json(&format!("/documents/{}", original["id"])).await? == expected);
        ensure!(bytes(&app, original, "file").await? == doc.bytes);
    }
    let report = app.json("/metrics").await?;
    let samples = |name: &str| {
        report["metrics"]
            .as_array()
            .unwrap()
            .iter()
            .find(|row| row["name"] == name)
            .unwrap()["count"]
            .clone()
    };
    ensure!(samples("ocr") == ids.len() && samples("metadata") == ids.len() + 3);
    let results = [&merged, &moved, &kept].map(|doc| {
        json!({"title":doc["title"], "pages":doc["pages"],
            "image_pages":doc["images"].as_array().unwrap().iter().map(|v| &v["page"]).collect::<Vec<_>>()})
    });
    insta::assert_json_snapshot!("pdf_edits", results);
    app.audit()?;
    println!("ok   PDF merging, reordering, removal, OCR and embedding reuse, fresh metadata");
    delete_sources(lib, app, &kept, january, &first_file).await?;
    legacy(lib).await
}

// Simulate a pre-upgrade working copy and an interruption during
// publication, then merge it with an image and retire both sources.
async fn delete_sources(
    lib: &Library,
    app: Backend,
    kept: &Value,
    scan: &Value,
    first_file: &[u8],
) -> Result<()> {
    let root = app.root.clone();
    let id = kept["id"].as_i64().context("edited id")?;
    let image_id = scan["id"].as_i64().context("scan id")?;
    let current_file = bytes(&app, kept, "file").await?;
    let path: String = app
        .db()?
        .query_row("SELECT path FROM documents WHERE id=?", [id], |r| r.get(0))?;
    let revision = std::path::Path::new(&path);
    let legacy = root
        .canonicalize()?
        .join("originals")
        .join(revision.file_name().unwrap());
    let output = app.published_file(id).await?;
    let temp = root.join(format!("modified/.{id}.tmp"));
    app.stop();
    fs::rename(revision, &legacy)?;
    fs::remove_file(&output)?;
    fs::write(&temp, b"interrupted")?;
    {
        let db = rusqlite::Connection::open(root.join("loom.sqlite"))?;
        db.execute(
            "UPDATE documents SET path=? WHERE id=?",
            rusqlite::params![legacy.to_str().unwrap(), id],
        )?;
    }

    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let doc = app.json(&format!("/documents/{id}")).await?;
    ensure!(bytes(&app, &doc, "file?variant=original").await? == first_file);
    ensure!(bytes(&app, &doc, "file?variant=modified").await? == current_file);
    ensure!(!legacy.exists() && !temp.exists() && revision.exists());
    let output = app.published_file(id).await?;
    let scan_output = app.published_file(image_id).await?;
    ensure!(output.symlink_metadata()?.is_file() && scan_output.is_symlink());
    files(&app, 6, 1)?;

    let sources = json!([{"id":id,"revision":doc["revision"]},
                         {"id":image_id,"revision":scan["revision"]}]);
    let merge = |app: &Backend, delete: bool| {
        app.http
            .post(format!("{}/documents/merge", app.url))
            .header("Idempotency-Key", "delete-selected")
            .json(&json!({"sources":sources, "delete_sources":delete}))
    };
    // Fail after the first source DELETE. The public request must roll
    // back the new document, the receipt and *both* source retirements.
    let db = rusqlite::Connection::open(root.join("loom.sqlite"))?;
    db.execute_batch(&format!(
        "CREATE TRIGGER reject_second_source BEFORE DELETE ON documents
         WHEN OLD.id={image_id} BEGIN SELECT raise(ABORT,'synthetic fault'); END;"
    ))?;
    request(merge(&app, true), 500).await?;
    db.execute_batch("DROP TRIGGER reject_second_source")?;
    ensure!(app.json("/documents").await?["total"] == 6);
    ensure!(bytes(&app, &doc, "file?variant=original").await? == first_file);
    ensure!(bytes(&app, scan, "file?variant=original").await? == lib.doc("january").bytes);
    files(&app, 6, 1)?;

    let merged = request(merge(&app, true), 201).await?;
    let new_id = merged["id"].as_i64().context("merged id")?;
    ensure!(new_id > id && merged["pages"] == 2 && text(&merged, 1)? == text(&doc, 1)?);
    ensure!(text(&merged, 2)? == text(scan, 1)?);
    for retired in [id, image_id] {
        ensure!(
            app.get(&format!("/documents/{retired}"))
                .send()
                .await?
                .status()
                == 404
        );
        ensure!(
            app.get(&format!("/documents/{retired}/file?variant=original"))
                .send()
                .await?
                .status()
                == 404
        );
    }
    ensure!(!revision.exists() && !scan_output.is_symlink() && !scan_output.exists());
    ensure!(!db
        .prepare("SELECT 1 FROM modified_files WHERE document_id IN (?,?)")?
        .exists([id, image_id])?);
    // The new PDF may reuse the retired source's title. In that case its
    // link must replace the old working copy at that same location.
    let destination = app.published_file(new_id).await?;
    ensure!(destination.is_symlink());
    if destination != output {
        ensure!(!output.is_symlink() && !output.exists());
    }
    let new_file = bytes(&app, &merged, "file?variant=original").await?;
    ensure!(
        new_file.starts_with(b"%PDF-")
            && new_file == bytes(&app, &merged, "file?variant=modified").await?
    );
    app.wait(5, 15).await?;
    ensure!(merged["images"].as_array().context("merged images")?.len() >= 2);
    for img in merged["images"].as_array().unwrap() {
        ensure!(bytes(&app, &merged, &format!("images/{}", img["id"]))
            .await?
            .starts_with(b"\x89PNG"));
    }
    files(&app, 5, 0)?;
    // Vector readiness can precede matching the merged PDF to smart
    // collections and releasing images of retired inputs.
    collections::settled(&app).await?;
    until("retired input cleanup", || {
        Ok(!db
            .prepare("SELECT 1 FROM pending_image_tasks")?
            .exists([])?)
    })
    .await?;
    app.audit()?;
    app.stop();

    // The retry no longer has source documents to look up. The committed
    // receipt still resolves to the new PDF and binds the destructive flag.
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    ensure!(request(merge(&app, true), 200).await?["id"] == new_id);
    request(merge(&app, false), 409).await?;
    let saved: String =
        app.db()?
            .query_row("SELECT path FROM documents WHERE id=?", [new_id], |r| {
                r.get(0)
            })?;
    let modified = app.published_file(new_id).await?;
    ensure!(modified.is_symlink() && fs::read(&modified)? == new_file);
    fs::remove_file(&modified)?;
    ensure!(bytes(&app, &merged, "file?variant=modified").await? == new_file);
    ensure!(modified.is_symlink());
    // A blocked unlink may not lose ownership of the managed original.
    fs::remove_file(&modified)?;
    fs::create_dir(&modified)?;
    app.delete(new_id).await?;
    ensure!(fs::read(&saved)? == new_file);
    ensure!(
        db.query_row(
            "SELECT count(*) FROM pending_files WHERE document_id=?",
            [new_id],
            |r| r.get::<_, i64>(0)
        )? == 1
    );
    app.stop();
    fs::remove_dir(&modified)?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    until("resumed file retirement", || {
        Ok(db.query_row("SELECT count(*) FROM pending_files", [], |r| {
            r.get::<_, i64>(0)
        })? == 0)
    })
    .await?;
    ensure!(!std::path::Path::new(&saved).exists());
    ensure!(request(merge(&app, true), 410).await?.is_object());
    files(&app, 4, 0)?;
    ensure!(fs::read_dir(root.join("modified"))?.count() == 4);
    until("merged document cleanup", || Ok(app.audit().is_ok())).await?;
    println!("ok   immutable originals, atomic merge deletion, durable retries and file recovery");
    Ok(())
}

fn files(app: &Backend, expected: usize, revisions: usize) -> Result<()> {
    ensure!(
        fs::read_dir(app.root.join("originals"))?.count() == expected
            && fs::read_dir(app.root.join("revisions"))?.count() == revisions,
        "unexpected temporary or superseded PDFs"
    );
    ensure!(
        app.db()?
            .query_row("SELECT count(*) FROM pending_uploads", [], |row| row
                .get::<_, i64>(0))?
            == 0
    );
    Ok(())
}

async fn legacy(lib: &Library) -> Result<()> {
    let root = lib.root.join("editing-legacy");
    let export = root.join("synthetic-import");
    let originals = export.join("raw_documents");
    fs::create_dir_all(&originals)?;
    let ledger = lib.doc("ledger");
    let mut index = Vec::new();
    let mut docs = Vec::new();
    for (id, count, text) in [
        (1, 2, "# Café\n\n<!-- page-break -->"),
        (2, 2, "One\n\nTwo"),
        // The transcript has all the expected separators but there are
        // only two physical sheets in this file.
        (
            3,
            3,
            "First\n<!-- page-break -->\nSecond\n<!-- page-break -->\nThird",
        ),
    ] {
        let path = format!("raw_documents/{id}.pdf");
        fs::write(export.join(&path), &ledger.bytes)?;
        index.push(json!({"id":id,"path":path,"bytes":ledger.bytes.len()}));
        docs.push(
            json!({"id":id,"title":format!("Legacy {id}"),"content":text,
            "mime_type":"application/pdf","page_count":count}),
        );
    }
    fs::write(originals.join("index.json"), serde_json::to_vec(&index)?)?;
    fs::write(export.join("documents.json"), serde_json::to_vec(&docs)?)?;
    fs::write(export.join("metadata.json"), "{}")?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    app.wait(3, 15).await?;
    let edit = |app: &Backend, doc: &Value, order: Value| {
        app.http
            .put(format!("{}/documents/{}/pages", app.url, doc["id"]))
            .json(&json!({"revision":doc["revision"],"pages":order}))
    };
    let complete = app.json("/documents/1").await?;
    let initial_file = app.published_file(1).await?;
    ensure!(initial_file == root.join("modified/Legacy 1.pdf") && initial_file.is_symlink());
    let partial = app.json("/documents/2").await?;
    let wrong = app.json("/documents/3").await?;
    request(edit(&app, &wrong, json!([1])), 422).await?;
    ensure!(app.json("/documents/3").await? == wrong);
    request(edit(&app, &partial, json!([1])), 422).await?;
    ensure!(app.json("/documents/2").await? == partial);
    files(&app, 3, 0)?;
    app.stop();

    // An unavailable metadata model must roll back the generated file
    // before returning a 503 response.
    let app = Backend::configured(
        root.clone(),
        &lib.runtime.url,
        &[("LOOM_METADATA_MODEL", "fixture-unavailable")],
    )
    .await?;
    request(
        app.http
            .post(format!("{}/documents/merge", app.url))
            .header("Idempotency-Key", "offline")
            .json(&json!({"delete_sources":true,"sources":[
            {"id":1,"revision":complete["revision"]},
            {"id":2,"revision":partial["revision"]}]})),
        503,
    )
    .await?;
    ensure!(app.json("/documents").await?["total"] == 3);
    request(edit(&app, &complete, json!([2, 1])), 503).await?;
    ensure!(app.json("/documents/1").await? == complete);
    ensure!(bytes(&app, &complete, "file").await? == ledger.bytes);
    files(&app, 3, 0)?;
    app.stop();

    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let moved = request(edit(&app, &complete, json!([2, 1])), 200).await?;
    ensure!(text(&moved, 1)?.is_empty() && text(&moved, 2)? == "# Café");
    ensure!(moved["title"] == "Café");
    let renamed = app.published_file(1).await?;
    ensure!(renamed == root.join("modified/Café.pdf") && renamed.symlink_metadata()?.is_file());
    ensure!(!initial_file.is_symlink() && !initial_file.exists());
    let blank = request(edit(&app, &moved, json!([1])), 200).await?;
    ensure!(blank["pages"] == 1 && blank["title"] == "Untitled");
    let blank_file = app.published_file(1).await?;
    ensure!(blank_file == root.join("modified/Untitled.pdf"));
    ensure!(!renamed.exists() && !renamed.is_symlink());
    ensure!(
        blank["content"] == "" && blank["page_ranges"] == json!([{"page":1,"start":0,"end":0}])
    );
    app.wait(3, 15).await?;
    let combined = request(
        app.http
            .post(format!("{}/documents/merge", app.url))
            .header("Idempotency-Key", "legacy")
            .json(
                &json!({"delete_sources":false,"sources":[{"id":1,"revision":blank["revision"]},
                                {"id":2,"revision":partial["revision"]}]}),
            ),
        201,
    )
    .await?;
    ensure!(combined["pages"] == 3 && combined["content"] == partial["content"]);
    ensure!(combined["page_ranges"] == json!([]));
    app.wait(4, 15).await?;
    app.stop();

    // Re-import must still recognize the pinned original as already owned.
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    ensure!(app.json("/documents").await?["total"] == 4);
    ensure!(app.json("/documents/1").await?["revision"] == blank["revision"]);
    ensure!(fs::read(originals.join("1.pdf"))? == ledger.bytes);
    files(&app, 4, 1)?;
    app.audit()?;
    let imported = app.published_file(2).await?;
    ensure!(imported == root.join("modified/Legacy 2.pdf"));
    ensure!(imported.is_symlink() && imported.metadata()?.permissions().readonly());
    ensure!(!originals.join("2.pdf").metadata()?.permissions().readonly());
    app.delete(1).await?;
    ensure!(!blank_file.exists() && !blank_file.is_symlink());
    ensure!(fs::read(originals.join("1.pdf"))? == ledger.bytes);
    files(&app, 3, 0)?;
    app.stop();
    // Reopening a library with the original import configuration must
    // neither resurrect a deleted document nor depend on an external scan.
    fs::remove_file(originals.join("2.pdf"))?;
    let app = Backend::start(root, &lib.runtime.url).await?;
    ensure!(app.json("/documents").await?["total"] == 3);
    ensure!(app.get("/documents/1").send().await?.status() == 404);
    ensure!(bytes(&app, &partial, "file?variant=original").await? == ledger.bytes);
    files(&app, 3, 0)?;
    println!("ok   safe legacy page breaks, blank sheets, failed edit rollback and reimport");
    Ok(())
}
