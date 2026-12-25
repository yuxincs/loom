//! Document list, search and detail responses share the same reader projection.
use crate::{
    auth, bad, chunks, collections, compose, download, duplicates, files, images, media, missing,
    ranking, refresh, upload, App, Reply,
};
use anyhow::{Context, Result};
use axum::{
    extract::{
        rejection::{JsonRejection, QueryRejection},
        DefaultBodyLimit, Path, Query, RawQuery, State,
    },
    http::StatusCode,
    response::IntoResponse,
    routing::{get, post, put},
    Extension, Json, Router,
};
use rusqlite::{named_params, Connection};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::time::Duration;
use tokio::time::{timeout_at, Instant};

pub(super) const SEARCH_PATH: &str = "/documents/search";

pub(super) fn routes() -> Router<App> {
    Router::new()
        .route("/documents", get(list).post(upload::upload))
        .route(
            SEARCH_PATH,
            post(search_documents).layer(DefaultBodyLimit::max(64 * 1024)),
        )
        .route("/documents/merge", post(compose::merge))
        .route("/documents/{id}/pages", put(compose::edit))
        .route("/documents/{id}/reprocess", post(refresh::reprocess))
        .route("/documents/{id}", get(detail).delete(delete_document))
        .route("/documents/{id}/file", get(download::get))
        .route("/documents/{id}/thumbnail", get(download::thumbnail))
        .route("/documents/{id}/images/{imageId}", get(images::get))
}

// Project background work only for documents sent to the client. These
// lookups use document ID indexes in the same read snapshot as the original.
const SELECT_DOCUMENT: &str =
    "SELECT id,title,date,pages,mime,path,content,status,page_ranges,page_corrections,
    CASE WHEN :ordinal IS NOT NULL THEN (
        SELECT c.start_char FROM document_chunks c
        WHERE c.document_id=documents.id AND c.ordinal=:ordinal
          AND c.model=:model AND c.text=:passage AND c.end_char-c.start_char=length(c.text)
          AND NOT EXISTS (SELECT 1 FROM previous_chunks p
                          WHERE p.document_id=c.document_id AND p.model=c.model)
    ) END AS passage_start,
    EXISTS(SELECT 1 FROM edited_documents WHERE document_id=documents.id) AS edited,
    (SELECT count(*) FROM document_matches WHERE document_id=documents.id) AS duplicate_count,
    EXISTS(SELECT 1 FROM ocr_refresh WHERE document_id=documents.id
           AND requested_at IS NOT NULL AND state='failed') AS reprocess_failed,
    CASE
        WHEN EXISTS(SELECT 1 FROM ocr_refresh WHERE document_id=documents.id
                    AND requested_at IS NOT NULL AND state IN ('pending','staged')) THEN 'ocr'
        WHEN status='failed' THEN NULL
        WHEN status='processing' THEN (
            SELECT CASE stage WHEN 'ocr' THEN 'ocr' WHEN 'index' THEN 'indexing' END
              FROM ingest_jobs WHERE document_id=documents.id)
        WHEN EXISTS(SELECT 1 FROM pending_embeddings
                    WHERE document_id=documents.id) THEN 'indexing'
        WHEN EXISTS(SELECT 1 FROM collection_jobs WHERE document_id=documents.id) THEN 'matching'
    END AS processing_stage FROM documents WHERE id=:id";

// Chunks include the raw title and separator in their offsets. The reader
// counts only OCR characters. Never locate a passage by searching the body
// for the first copy of its text, since identical passages can repeat.
fn snippet_range(
    row: &rusqlite::Row,
    passage: &str,
    snippet: &str,
    skip: usize,
) -> Result<Option<std::ops::Range<usize>>> {
    let len = snippet.chars().count();
    let Some(offset) = row.get::<_, Option<usize>>("passage_start")? else {
        return Ok(None);
    };
    let title = row.get_ref("title")?.as_str()?;
    let content = row.get_ref("content")?.as_str()?;
    let source = title.chars().chain(['\n']).chain(content.chars());
    if !source
        .skip(offset)
        .take(passage.chars().count())
        .eq(passage.chars())
    {
        return Ok(None);
    }
    let prefix = title.chars().count() + 1;
    let start = (offset + skip).saturating_sub(prefix);
    let end = (offset + skip + len).saturating_sub(prefix);
    Ok((start < end).then_some(start..end))
}

fn info(
    c: &Connection,
    row: &rusqlite::Row,
    term: &str,
    full: bool,
    passage: Option<String>,
) -> Result<Value> {
    let id: i64 = row.get("id")?;
    let text = row.get_ref("content")?.as_str()?;
    let path = row.get::<_, String>("path")?;
    let ranges = row.get::<_, Option<String>>("page_ranges")?;
    let corrections = row.get::<_, Option<String>>("page_corrections")?;
    let mut d = json!({
        "id":id,
        "title":row.get::<_,String>("title")?,
        "date":row.get::<_,String>("date")?,
        "pages":row.get::<_,Option<i64>>("pages")?.filter(|&count| count > 0),
        "mime":row.get::<_,String>("mime")?,
        "original":std::path::Path::new(&path).is_file(),
        "revision":compose::revision(&path, corrections.as_deref()),
        "collection_ids":collections::ids(c, id)?,
        "duplicate_count":row.get::<_,i64>("duplicate_count")?,
        "status":row.get::<_,String>("status")?
    });
    if row.get::<_, bool>("edited")? || files::corrected(corrections.as_deref()) {
        d["modified"] = json!(true);
    }
    if let Some(stage) = row.get::<_, Option<String>>("processing_stage")? {
        if d["status"] == "failed" && stage == "ocr" {
            d["status"] = json!("processing");
        }
        d["processing_stage"] = json!(stage);
    }
    if row.get::<_, bool>("reprocess_failed")? {
        d["reprocess_failed"] = json!(true);
    }
    if d["title"] == "" {
        d["title"] = json!(if d["status"] == "processing" {
            "Processing document"
        } else {
            "Untitled"
        });
    }
    // A matching file revision alone says nothing about a new transcript.
    // Hash the reader's projection in the same snapshot on both endpoints,
    // before adding query-dependent snippets or a one-off upload flag.
    let images = images::manifest(c, id)?;
    let matches = if d["duplicate_count"] == 0 {
        json!([])
    } else {
        duplicates::matches(c, id)?
    };
    let mut version = Sha256::new();
    serde_json::to_writer(&mut version, &(&d, &ranges, &images, &matches))?;
    version.update(text.as_bytes());
    d["detail_revision"] = json!(format!("{:x}", version.finalize()));
    let (snippet, range) = if let Some(passage) = passage {
        let (snippet, skip) = ranking::snippet_with_start(&passage, term);
        let range = snippet_range(row, &passage, &snippet, skip)?;
        (snippet, range)
    } else {
        ranking::keyword_snippet(c, id, text, term)?
    };
    if let Some(range) = range {
        d["snippet_range"] = json!(range);
    }
    d["snippet"] = Value::String(snippet);
    if full {
        d["content"] = json!(text);
        d["images"] = images;
        d["duplicate_matches"] = matches;
        d["page_ranges"] =
            serde_json::from_str(ranges.as_deref().unwrap_or("[]")).context("OCR page offsets")?;
        d["page_corrections"] = serde_json::from_str(corrections.as_deref().unwrap_or("[]"))
            .context("Scan corrections")?;
    }
    Ok(d)
}

pub(super) async fn one(app: &App, id: i64) -> Reply {
    one_with_duplicate(app, id, false).await
}

pub(super) async fn one_with_duplicate(app: &App, id: i64, duplicate: bool) -> Reply {
    let (mut doc, path) = app
        .request_db(move |c| {
            // Read Markdown, page offsets and images from one snapshot.
            let tx = c.transaction()?;
            let doc = {
                let mut stmt = tx.prepare(SELECT_DOCUMENT)?;
                let mut rows = stmt.query(named_params! {":id": id})?;
                let row = rows.next()?.ok_or_else(missing)?;
                (
                    info(&tx, row, "", true, None)?,
                    row.get::<_, String>("path")?,
                )
            };
            tx.commit()?;
            Ok(doc)
        })
        .await?;
    if duplicate {
        doc["upload_duplicate"] = json!(true);
    }
    // Some exports omit page counts. Probe only this PDF after closing
    // the read transaction, keeping OCR and metadata available on failure.
    if doc["mime"] == "application/pdf" && doc["original"] == true && doc["pages"].is_null() {
        if let Ok(Ok(Some(count))) =
            tokio::time::timeout(Duration::from_secs(5), media::pdf_page_count(path.as_ref())).await
        {
            doc["pages"] = json!(count);
        }
    }
    Ok(Json(doc).into_response())
}

async fn detail(State(app): State<App>, Path(id): Path<i64>) -> Reply {
    one(&app, id).await
}

#[derive(Deserialize, Default)]
#[serde(default, deny_unknown_fields)]
struct Filters {
    collection: Option<i64>,
    duplicates: bool,
    ids: Option<String>,
    sort: String,
    offset: usize,
    limit: Option<usize>,
}

#[derive(Deserialize)]
struct DocumentSearch {
    q: String,
    #[serde(default)]
    semantic: bool,
    // Validate the remaining keys as the same closed set accepted by GET.
    #[serde(flatten)]
    filters: Value,
}

#[derive(Serialize)]
struct SearchResults {
    documents: Vec<Value>,
    duplicate_total: i64,
    indexed: usize,
    indexed_chunks: i64,
    total: usize,
    total_chunks: i64,
}

async fn list(
    State(app): State<App>,
    Extension(auth::SearchDeadline(deadline)): Extension<auth::SearchDeadline>,
    params: Result<Query<Filters>, QueryRejection>,
) -> Reply {
    let Query(filters) = params.map_err(|_| bad("Invalid document filters"))?;
    page(app, deadline, filters, String::new(), false).await
}

async fn search_documents(
    State(app): State<App>,
    Extension(auth::SearchDeadline(deadline)): Extension<auth::SearchDeadline>,
    RawQuery(query): RawQuery,
    body: Result<Json<DocumentSearch>, JsonRejection>,
) -> Reply {
    // Deserialization errors can include the submitted text. Keep it out of responses.
    let Json(input) = body.map_err(|_| bad("Invalid search parameters"))?;
    let q = input.q.trim().to_lowercase();
    if query.is_some() || q.is_empty() || input.q.chars().count() > 256 || q.chars().count() > 256 {
        return Err(bad("Invalid search parameters"));
    }
    let filters =
        serde_json::from_value(input.filters).map_err(|_| bad("Invalid search parameters"))?;
    page(app, deadline, filters, q, input.semantic).await
}

async fn page(app: App, deadline: Instant, mut f: Filters, q: String, semantic: bool) -> Reply {
    use ranking::budget::KEYWORD_RESERVE;
    let limit = f.limit.unwrap_or(30);
    if !(1..=100).contains(&limit)
        || f.collection.is_some_and(|id| id <= 0)
        || f.ids.as_ref().is_some_and(|ids| ids.len() > 8192)
        || !matches!(
            f.sort.as_str(),
            "" | "title" | "recent" | "oldest" | "relevance"
        )
    {
        return Err(bad("Invalid search parameters"));
    }
    // A search always uses one selection for both retrieval and reranking.
    let client = app.models.client();
    let (model, vector) = if semantic {
        let cutoff = deadline - KEYWORD_RESERVE;
        match timeout_at(cutoff, app.embed(&client, &q, true)).await {
            Ok(Ok(pair)) if Instant::now() < cutoff => pair,
            Ok(Err(e)) => {
                eprintln!("Embedding unavailable; using keyword results: {e:#}");
                Default::default()
            }
            Ok(Ok(_)) | Err(_) => Default::default(),
        }
    } else {
        Default::default()
    };
    // Always rerank the same pool, even for a small limit or a range that
    // starts partway through the pool. Apply the requested slice afterwards.
    let (rerank, fetch) = if client.rerank_enabled()
        && !model.is_empty()
        && matches!(f.sort.as_str(), "" | "relevance")
        && f.offset < ranking::POOL
    {
        let skip = std::mem::take(&mut f.offset);
        (Some((q.clone(), skip)), ranking::POOL.max(skip + limit))
    } else {
        (None, limit)
    };
    let mut result = app
        .read_db((!q.is_empty()).then_some(deadline), move |c| {
            let snapshot = c.transaction()?;
            let result = search(&snapshot, &q, f, fetch, &model, &vector)?;
            snapshot.commit()?;
            Ok(result)
        })
        .await?;
    if let Some((q, skip)) = rerank {
        let docs = &mut result.documents;
        let n = ranking::POOL.min(docs.len());
        if let Err(e) = ranking::rerank(&app, &client, &q, &mut docs[..n], deadline).await {
            eprintln!("Reranker unavailable; using fused ranks: {e:#}");
        }
        docs.drain(..skip.min(docs.len()));
        docs.truncate(limit);
    }
    Ok(Json(result).into_response())
}

fn search(
    c: &Connection,
    q: &str,
    f: Filters,
    limit: usize,
    model: &str,
    vector: &[u8],
) -> Result<SearchResults> {
    let offset = f.offset;
    let total_chunks: i64 =
        c.query_row("SELECT count(*) FROM document_chunks", [], |r| r.get(0))?;
    let indexed_chunks: i64 = c.query_row(
        "SELECT count(*) FROM document_chunks WHERE vector IS NOT NULL AND (?1='' OR model=?1)
         AND (ordinal,document_id) NOT IN embedding_replacements",
        [model],
        |r| r.get(0),
    )?;
    let ranking::Pool { hits, best } = ranking::candidates(
        c,
        q,
        model,
        vector,
        ranking::Selection {
            collection: f.collection,
            duplicates: f.duplicates,
            ids: f.ids.as_deref(),
            sort: &f.sort,
        },
    )?;
    // Index progress describes the whole library, even when only a
    // collection's passages were scored.
    let indexed = if model.is_empty() || f.collection.is_some() {
        c.query_row(
            "SELECT count(DISTINCT document_id) FROM searchable_chunks WHERE (?1='' OR model=?1)
             AND (ordinal,document_id) NOT IN embedding_replacements",
            [model],
            |r| r.get::<_, usize>(0),
        )?
    } else {
        best.len()
    };
    let duplicate_total: i64 =
        c.query_row("SELECT count(*) FROM duplicate_documents", [], |r| r.get(0))?;
    let total = hits.len();
    let mut documents = Vec::with_capacity(limit.min(total));
    let mut get = c.prepare(SELECT_DOCUMENT)?;
    for hit in hits.into_iter().skip(offset).take(limit) {
        let id = hit.id;
        let passage = ranking::passage(c, &best, model, id)?;
        let mut rows = get.query(named_params! {
            ":id": id, ":ordinal": best.get(&id).map(|v| v.1),
            ":model": model, ":passage": passage,
        })?;
        let row = rows.next()?.context("Missing search result document")?;
        documents.push(info(c, row, q, false, passage)?);
    }
    Ok(SearchResults {
        documents,
        duplicate_total,
        indexed,
        indexed_chunks,
        total,
        total_chunks,
    })
}

async fn delete_document(State(app): State<App>, Path(id): Path<i64>) -> Reply {
    let wake = app.wake.clone();
    let cleanup = app.image_cleanup.clone();
    let file_wake = app.file_wake.clone();
    app.request_db(move |c| {
        if !chunks::remove(c, id)? {
            return Err(missing());
        }
        cleanup.notify_one();
        file_wake.notify_one();
        wake.notify_one(); // The earliest retry may have been cancelled.
        Ok(())
    })
    .await?;
    files::finish(&app, &[id]).await;
    Ok(StatusCode::NO_CONTENT.into_response())
}
