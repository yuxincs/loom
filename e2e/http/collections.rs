//! Exercise collection decisions through the backend's public API and isolated model fixtures.
use crate::harness::{until, Backend, Library};
use anyhow::{ensure, Context, Result};
use rusqlite::Connection;
use serde_json::{json, Value};
use std::{fs, sync::atomic::Ordering, time::Duration};
use tokio::time::{sleep, timeout, Instant};

pub async fn save(app: &Backend, id: Option<i64>, name: &str, description: &str) -> Result<i64> {
    let url = format!("{}/collections", app.url);
    let request = match id {
        Some(id) => app.http.put(format!("{url}/{id}")),
        None => app.http.post(url),
    };
    let response = request
        .json(&json!({"name":name,"description":description}))
        .send()
        .await?;
    ensure!(response.status() == if id.is_some() { 200 } else { 201 });
    let saved = response.json::<Value>().await?;
    let key = saved["id"].as_i64().context("missing collection ID")?;
    ensure!(id.is_none_or(|id| id == key) && saved["name"] == name.trim());
    Ok(key)
}

pub(super) async fn set_member(app: &Backend, id: i64, doc: i64, include: bool) -> Result<()> {
    let url = format!("{}/collections/{id}/documents/{doc}", app.url);
    let req = if include {
        app.http.put(url)
    } else {
        app.http.delete(url)
    };
    ensure!(req.send().await?.status() == 204);
    Ok(())
}

pub(super) async fn settled(app: &Backend) -> Result<Value> {
    let deadline = Instant::now() + Duration::from_secs(15);
    loop {
        let state = app.json("/collections").await?;
        let rows = state["collections"]
            .as_array()
            .context("missing collections")?;
        if rows.iter().all(|row| row["pending"] == 0) {
            return Ok(state["collections"].clone());
        }
        ensure!(
            Instant::now() < deadline,
            "collection matching timeout: {state}"
        );
        sleep(Duration::from_millis(50)).await;
    }
}

// Check sidebar counts against complete member lists. Ignore document order
// here because default browsing sorts on the upload date.
pub async fn members(app: &Backend, id: i64, expected: &[i64]) -> Result<()> {
    let rows = settled(app).await?;
    let row = rows
        .as_array()
        .unwrap()
        .iter()
        .find(|row| row["id"] == id)
        .context("missing collection")?;
    let list = app.json(&format!("/documents?collection={id}")).await?;
    let mut ids = list["documents"]
        .as_array()
        .context("missing members")?
        .iter()
        .map(|d| d["id"].as_i64().context("missing document ID"))
        .collect::<Result<Vec<_>>>()?;
    ids.sort_unstable();
    ensure!(
        ids == expected && row["count"] == ids.len() && list["total"] == ids.len(),
        "collection {row} has {ids:?}, expected {expected:?}"
    );
    Ok(())
}

pub async fn run(lib: &Library) -> Result<()> {
    let app = &lib.backend;
    let url = format!("{}/collections", app.url);
    ensure!(settled(app).await? == json!([]));
    let calls = || lib.runtime.reranks.calls.lock().unwrap().len();
    let before = calls();
    let saved = save(app, None, " Saved ", "  ").await?;
    members(app, saved, &[]).await?;
    ensure!(calls() == before);
    for (body, status) in [
        (json!({"name":"  "}), 400),
        (json!({"name":"a".repeat(101)}), 400),
        (json!({"name":"Long","description":"a".repeat(1501)}), 400),
        (json!({"name":"saved"}), 409),
    ] {
        ensure!(app.http.post(&url).json(&body).send().await?.status() == status);
    }
    ensure!(
        app.http
            .put(format!("{url}/{saved}/documents/9999"))
            .send()
            .await?
            .status()
            == 404
    );
    ensure!(app.get("/documents?collection=0").send().await?.status() == 400);

    let january = lib.ids["january"];
    let march = lib.ids["march"];
    let bike = lib.ids["bicycle"];
    let hotel = lib.ids["hotel"];
    set_member(app, saved, january, true).await?;
    set_member(app, saved, january, true).await?;
    let bills = save(app, None, "Bills", " electricity ").await?;
    let travel = save(app, None, "Travel", "lodging").await?;
    members(app, bills, &[january, march]).await?;
    members(app, travel, &[hotel]).await?;
    members(app, saved, &[january]).await?;
    let docs = app.json("/documents?sort=title").await?;
    let memberships = docs["documents"]
        .as_array()
        .unwrap()
        .iter()
        .map(|doc| json!({"title":doc["title"],"collections":doc["collection_ids"]}))
        .collect::<Vec<_>>();
    let results = json!({"collections":settled(app).await?, "documents":memberships});
    insta::assert_json_snapshot!("memberships", results);
    let hits = app
        .search(json!({"q":"march", "collection":bills, "semantic":true, "limit":1}))
        .await?;
    ensure!(hits["total"] == 2 && hits["documents"][0]["id"] == march);
    ensure!(
        app.search(json!({"q":"Lisbon", "collection":bills}))
            .await?["total"]
            == 0
    );

    // Editing a rule can retire old automatic matches without undoing either
    // a manual inclusion or an explicit rejection of a positive match.
    set_member(app, bills, january, false).await?;
    set_member(app, bills, bike, true).await?;
    save(app, Some(bills), "Utilities", "invoice").await?;
    members(app, bills, &[march, bike]).await?;
    save(app, Some(bills), "Trips", "lodging").await?;
    members(app, bills, &[bike, hotel]).await?;
    save(app, Some(bills), "Trips", "").await?;
    members(app, bills, &[bike, hotel]).await?;
    set_member(app, bills, hotel, false).await?;
    members(app, bills, &[bike]).await?;
    println!("ok   manual and smart collections, backfill, filtering and membership overrides");
    restart(lib).await?;
    imported_sections(lib).await
}

async fn restart(lib: &Library) -> Result<()> {
    let root = lib.root.join("collections");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let original = app.upload(lib.doc("january")).await?;
    app.wait(1, 30).await?;
    app.stop();
    // Simulate the previous schema with a type that must cease to be searchable.
    Connection::open(root.join("loom.sqlite"))?.execute_batch(
        "DROP TABLE model_settings;
         ALTER TABLE ocr_refresh_parts DROP COLUMN ocr_model;
         ALTER TABLE documents ADD COLUMN kind TEXT NOT NULL DEFAULT 'OldCategory';
         PRAGMA user_version=3;",
    )?;
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    app.wait(1, 30).await?;
    ensure!(!app.db()?.table_exists(None, "document_types")?);
    ensure!(app.json("/settings/models").await?["overrides"] == json!({}));
    ensure!(app
        .db()?
        .column_exists(None, "ocr_refresh_parts", "ocr_model")?);
    ensure!(
        app.db()?.query_row(
            "SELECT count(*) FROM pragma_table_info('documents') WHERE name='kind'",
            [],
            |r| r.get::<_, i64>(0)
        )? == 0
    );
    ensure!(app.search(json!({"q":"OldCategory"})).await?["total"] == 0);
    ensure!(settled(&app).await? == json!([]));

    let runtime = &lib.runtime;
    let calls = || runtime.reranks.calls.lock().unwrap().len();
    let before = calls();
    runtime.reranks.fail.store(true, Ordering::SeqCst);
    let bills = save(&app, None, "Bills", "electricity").await?;
    until("unavailable collection reranker", || Ok(calls() > before)).await?;
    let list = app.json("/collections").await?;
    ensure!(list["collections"][0]["pending"] == 1 && list["collections"][0]["count"] == 0);
    let before_upgrade = app.json(&format!("/documents/{original}")).await?;
    let embeddings = runtime.embeddings.calls.lock().unwrap().len();
    app.stop();
    // Upgrade a populated version 4 library with unfinished matching work.
    Connection::open(root.join("loom.sqlite"))?.execute_batch(
        "ALTER TABLE documents ADD COLUMN correspondent TEXT NOT NULL DEFAULT 'LegacySender';
         PRAGMA user_version=4;",
    )?;
    runtime.reranks.fail.store(false, Ordering::SeqCst);
    let app = Backend::start(root, &lib.runtime.url).await?;
    members(&app, bills, &[original]).await?;
    ensure!(!app
        .db()?
        .prepare("SELECT 1 FROM pragma_table_info('documents') WHERE name='correspondent'")?
        .exists([])?);
    ensure!(app.search(json!({"q":"LegacySender"})).await?["total"] == 0);
    let upgraded = app.json(&format!("/documents/{original}")).await?;
    for field in [
        "id",
        "title",
        "date",
        "content",
        "page_ranges",
        "revision",
        "images",
    ] {
        ensure!(upgraded[field] == before_upgrade[field]);
    }
    ensure!(upgraded.get("correspondent").is_none());
    ensure!(runtime.embeddings.calls.lock().unwrap().len() == embeddings);

    // A late model response must respect removal while its request was running.
    let paused = runtime.reranks.pause_next();
    let meters = save(&app, None, "Meters", "meter").await?;
    let release = timeout(Duration::from_secs(5), paused).await??;
    let matching = app.json(&format!("/documents/{original}")).await?;
    ensure!(matching["status"] == "ready" && matching["processing_stage"] == "matching");
    set_member(&app, meters, original, false).await?;
    let _ = release.send(());
    let fresh = app.upload(lib.doc("march")).await?;
    app.wait(2, 30).await?;
    members(&app, bills, &[original, fresh]).await?;
    members(&app, meters, &[fresh]).await?;
    let doc = app.json(&format!("/documents/{fresh}")).await?;
    ensure!(doc["collection_ids"] == json!([bills, meters]));
    ensure!(doc.get("processing_stage").is_none());
    let url = format!("{}/collections/{meters}", app.url);
    ensure!(app.http.delete(&url).send().await?.status() == 204);
    ensure!(app.http.delete(&url).send().await?.status() == 404);
    ensure!(app.json(&format!("/documents/{fresh}")).await?["collection_ids"] == json!([bills]));
    app.delete(fresh).await?;
    members(&app, bills, &[original]).await?;
    app.audit()?;
    println!("ok   legacy field removal, smart collection recovery, later uploads and cascades");
    Ok(())
}

// A Paperless-shaped export built solely from the fictional corpus. The
// only matching term is beyond the ten passages that fit in a single call.
async fn imported_sections(lib: &Library) -> Result<()> {
    let root = lib.root.join("import-test");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let equipment = save(&app, None, "Equipment", "barometer").await?;
    app.stop();

    let export = root.join("synthetic-import");
    let originals = export.join("raw_documents");
    fs::create_dir_all(&originals)?;
    let ledger = lib.doc("ledger");
    fs::write(originals.join("ledger.pdf"), &ledger.bytes)?;
    fs::write(
        originals.join("index.json"),
        json!([{"id":42, "path":"raw_documents/ledger.pdf", "bytes":ledger.bytes.len()}])
            .to_string(),
    )?;
    fs::write(
        export.join("metadata.json"),
        json!({
            "document_types":[{"id":5, "name":"LegacyType"}],
            "correspondents":[{"id":7,"name":"Greenhouse Supplies"}]
        })
        .to_string(),
    )?;
    let mut text = String::new();
    for n in 1..=14 {
        text.push_str(&format!(
            "## Section {n}\n\n{}\n\n",
            "seedling tray ".repeat(80)
        ));
    }
    text.push_str("## Final section\n\nOutdoor barometer");
    fs::write(
        export.join("documents.json"),
        json!([{
            "id":42,"title":"Inventory","created_date":"2026-03-01","document_type":5,
            "correspondent":7,"content":text,"mime_type":"application/pdf"
        }])
        .to_string(),
    )?;

    let calls = || lib.runtime.reranks.calls.lock().unwrap().len();
    let before = calls();
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    app.wait(1, 30).await?;
    let page = app.json("/documents").await?;
    let doc = &page["documents"][0];
    let id = doc["id"].as_i64().context("imported document ID")?;
    // This export deliberately omits page_count. Opening the two-page
    // fixture must recover its full extent without exposing a local path.
    let detail = app.json(&format!("/documents/{id}")).await?;
    ensure!(detail["pages"] == 2 && detail.get("path").is_none());
    // A recovered page count says nothing about the imported text's layout.
    ensure!(detail["page_ranges"] == json!([]) && detail["content"] == text);
    for payload in [doc, &detail] {
        ensure!(payload.get("correspondent").is_none() && payload.get("type").is_none());
    }
    ensure!(app.search(json!({"q":"Greenhouse Supplies"})).await?["total"] == 0);
    ensure!(app.search(json!({"q":"LegacyType"})).await?["total"] == 0);
    members(&app, equipment, &[id]).await?;
    let chunks = page["total_chunks"].as_u64().context("passage count")? as usize;
    ensure!(chunks > 10);
    {
        let calls = lib.runtime.reranks.calls.lock().unwrap();
        let requests = &calls[before..];
        ensure!(requests.len() == chunks.div_ceil(10));
        let inputs = requests
            .iter()
            .flat_map(|r| r["documents"].as_array().unwrap())
            .collect::<Vec<_>>();
        ensure!(
            inputs.len() == chunks
                && inputs
                    .last()
                    .unwrap()
                    .as_str()
                    .unwrap()
                    .contains("barometer")
        );
    }
    let matched = calls();
    save(&app, Some(equipment), "Instruments", "barometer").await?;
    app.stop();
    // Reimporting the same file or just changing the collection name is free.
    let app = Backend::start(root, &lib.runtime.url).await?;
    app.wait(1, 30).await?;
    members(&app, equipment, &[id]).await?;
    ensure!(calls() == matched);
    app.audit()?;
    println!(
        "ok   import ignores legacy fields and matches later passages without repeated scoring"
    );
    Ok(())
}
