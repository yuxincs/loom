//! Exercise the lexical signal independently and as part of fused search.
use crate::{
    corpus::{stamp, Document},
    harness::{until, Backend, Library},
};
use anyhow::{ensure, Context, Result};
use rusqlite::Connection;
use serde_json::json;
use std::sync::atomic::Ordering;

async fn ids(app: &Backend, query: &str, semantic: bool) -> Result<Vec<i64>> {
    let result = app.search(json!({"q":query, "semantic":semantic})).await?;
    let docs = result["documents"].as_array().context("search results")?;
    ensure!(result["total"] == docs.len());
    docs.iter()
        .map(|d| d["id"].as_i64().context("search result ID"))
        .collect()
}

async fn repeated_passage(lib: &Library, app: &Backend, count: usize) -> Result<()> {
    // Two chunks have identical 220-character previews. Only the second
    // includes the fixture's synonym for "bike", beyond the preview.
    let prefix = "🪴 grove ".repeat(10);
    let paragraph = format!("{prefix}lavender {}", "green ".repeat(140));
    let first = format!("{paragraph}archive\n\n");
    let body = format!("{first}{paragraph}bicycle Café");
    let doc = Document {
        name: "terrace.png".into(),
        bytes: stamp([190, 62, 14])?,
        title: "Terrace 🪴".into(),
        record: json!({"pages":1, "markdown":body}),
    };
    lib.fixtures(&[(doc.key(), doc.record.clone())])?;
    let id = app.upload(&doc).await?;
    app.wait(count + 1, 15).await?;
    lib.fixtures(&[])?;
    let detail = app.json(&format!("/documents/{id}")).await?;
    ensure!(detail["content"] == body);
    let start = prefix.chars().count() - 55;
    let preview: String = body.chars().skip(start).take(220).collect();
    ensure!(body.matches(&preview).count() == 2);
    for (semantic, offset) in [(false, start), (true, first.chars().count() + start)] {
        let page = app
            .search(json!({"q":"lavender bike", "ids":id.to_string(), "semantic":semantic}))
            .await?;
        let hit = &page["documents"][0];
        ensure!(hit["id"] == id && hit["detail_revision"] == detail["detail_revision"]);
        ensure!(hit["snippet"] == preview);
        ensure!(hit["snippet_range"] == json!({"start":offset, "end":offset + 220}));
    }
    // FTS5 can match an accent-free query well beyond the opening text.
    let page = app
        .search(json!({"q":"cafe", "ids":id.to_string()}))
        .await?;
    let hit = &page["documents"][0];
    let end = body.chars().count();
    ensure!(hit["snippet_range"] == json!({"start":end - 4 - 55, "end":end}));
    ensure!(hit["snippet"]
        .as_str()
        .context("accented match")?
        .ends_with("Café"));
    let page = app
        .search(json!({"q":"terrace", "ids":id.to_string()}))
        .await?;
    ensure!(page["total"] == 1 && page["documents"][0].get("snippet_range").is_none());
    Ok(())
}

pub async fn run(lib: &Library) -> Result<()> {
    let root = lib.root.join("bm25");
    let runtime = &lib.runtime;
    let app = Backend::configured(root.clone(), &runtime.url, &[("LOOM_RERANK_MODEL", "")]).await?;
    // The first three have identical lengths and word sets. Our embedding
    // fixture ties them. Only term frequency and title weight break that tie.
    let mut docs = Vec::new();
    for (i, (title, body)) in [
        ("Grove note", "Marigold note grove note"),
        ("Note grove", "Marigold marigold marigold note"),
        ("Marigold note", "Grove note grove note"),
        ("Alpine plants", "Café on a hillside forest trail"),
        ("Bicycle storage", "Bicycle storage"),
    ]
    .into_iter()
    .enumerate()
    {
        docs.push(Document {
            name: format!("plants-{i}.png"),
            bytes: stamp([i as u8, 96, 28])?,
            title: title.into(),
            record: json!({"pages":1,"markdown":body}),
        });
    }
    lib.fixtures(
        &docs
            .iter()
            .map(|d| (d.key(), d.record.clone()))
            .collect::<Vec<_>>(),
    )?;
    let mut uploaded = [0; 5];
    for (id, doc) in uploaded.iter_mut().zip(&docs) {
        *id = app.upload(doc).await?;
    }
    let [single, repeated, title, other, storage] = uploaded;
    app.wait(docs.len(), 15).await?;
    lib.fixtures(&[])?;
    let ranked = [title, repeated, single];
    ensure!(ids(&app, "marigold", false).await? == ranked);
    ensure!(ids(&app, "marigold", true).await? == [title, repeated, single, other, storage]);

    // The fixture embeds "bike" as "bicycle". Only the alpine scan matches
    // "on", which gives it the sole BM25 vote but very little cosine overlap.
    // Equal reciprocal ranks would put it first for both queries. With twice
    // the normalized cosine weight, it needs a stronger word to win.
    ensure!(ids(&app, "bike on loan", false).await? == [other]);
    ensure!(ids(&app, "bike on loan", true).await? == [storage, other, single, repeated, title]);
    ensure!(ids(&app, "bike hillside", true).await? == [other, storage, single, repeated, title]);

    // FTS folds the accent while the fixture embeds the two spellings
    // separately. Constant cosine scores must leave the sole BM25 hit first.
    ensure!(ids(&app, "cafe", true).await? == [other, single, repeated, title, storage]);
    runtime.embeddings.fail.store(true, Ordering::SeqCst);
    let fallback = ids(&app, "marigold absentterm", true).await;
    runtime.embeddings.fail.store(false, Ordering::SeqCst);
    ensure!(fallback? == ranked);
    ensure!(ids(&app, r#""cafe" NOT (missing:*"#, false).await? == [other]);
    ensure!(ids(&app, ":::***()", false).await?.is_empty());
    let filtered = app
        .search(json!({"q":"marigold", "ids":format!("{single},{other}")}))
        .await?;
    ensure!(filtered["total"] == 1 && filtered["documents"][0]["id"] == single);

    // Recreate a version-five library with a complete vector index but no FTS.
    app.stop();
    Connection::open(root.join("loom.sqlite"))?.execute_batch(
        "DROP TRIGGER documents_fts_insert;
         DROP TRIGGER documents_fts_update;
         DROP TRIGGER documents_fts_delete;
         DROP TABLE documents_fts;
         PRAGMA user_version=5;",
    )?;
    let calls = || runtime.embeddings.calls.lock().unwrap().len();
    let before = calls();
    let app = Backend::start(root, &runtime.url).await?;
    app.wait(docs.len(), 15).await?;
    ensure!(ids(&app, "marigold", false).await? == ranked);
    ensure!(
        calls() == before,
        "FTS backfill regenerated compatible vectors"
    );

    // Replace a title-only match through the actual OCR publication path.
    lib.fixtures(&[(
        docs[2].key(),
        json!({"pages":1,"markdown":"# Sunflower beds"}),
    )])?;
    let response = app
        .http
        .post(format!("{}/documents/{title}/reprocess", app.url))
        .send()
        .await?;
    ensure!(response.status() == 202);
    let db = app.db()?;
    until("replacement OCR publication", || {
        Ok(db
            .prepare("SELECT 1 FROM ocr_refresh WHERE document_id=? AND state='applied'")?
            .exists([title])?)
    })
    .await?;
    app.wait(docs.len(), 15).await?;
    lib.fixtures(&[])?;
    ensure!(ids(&app, "marigold", false).await? == [repeated, single]);
    ensure!(ids(&app, "sunflower", false).await? == [title]);
    repeated_passage(lib, &app, docs.len()).await?;
    app.delete(title).await?;
    ensure!(ids(&app, "sunflower", false).await?.is_empty());
    // The public document join could hide an orphaned posting.
    ensure!(!db
        .prepare("SELECT 1 FROM documents_fts WHERE documents_fts MATCH 'sunflower'")?
        .exists([])?);
    app.audit()?;
    println!("ok   BM25 ranking, fallback, migration, OCR publication and deletion");
    Ok(())
}
