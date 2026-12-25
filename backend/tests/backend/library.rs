//! Stable projections are checked with insta. Variable timings and binary
//! responses have separate invariants so they cannot churn the golden files.
use crate::{
    harness::{Backend, Library, API_PREFIX},
    models,
};
use anyhow::{ensure, Context, Result};
use reqwest::{
    multipart::{Form, Part},
    StatusCode,
};
use serde_json::{json, Value};
use std::{sync::atomic::Ordering, time::Duration};

pub async fn documents(lib: &Library) -> Result<()> {
    let backend = &lib.backend;
    let mut details = Vec::new();
    let mut available = 0;
    let summaries = backend.json("/documents?limit=100").await?;
    for doc in &lib.docs {
        let id = lib.ids[&doc.name];
        let path = format!("/documents/{id}");
        let detail = backend.json(&path).await?;
        let summary = summaries["documents"]
            .as_array()
            .context("library")?
            .iter()
            .find(|row| row["id"] == id)
            .context("missing summary")?;
        ensure!(detail["detail_revision"]
            .as_str()
            .is_some_and(|v| !v.is_empty()));
        ensure!(
            summary["revision"] == detail["revision"]
                && summary["detail_revision"] == detail["detail_revision"]
        );
        ensure!(summary.get("content").is_none() && summary.get("images").is_none());
        for payload in [summary, &detail] {
            ensure!(payload.get("correspondent").is_none());
            ensure!(payload.get("snippet_range").is_none());
        }
        ensure!(detail.get("type").is_none() && detail["collection_ids"] == json!([]));
        ensure!(
            detail["original"] == true
                && detail["status"] == "ready"
                && detail["pages"] == doc.record["pages"]
        );
        ensure!(!detail["content"].as_str().unwrap_or("").is_empty());
        ensure!(detail.get("modified").is_none());
        let ext = match detail["mime"].as_str() {
            Some("application/pdf") => "pdf",
            Some("image/png") => "png",
            Some("image/jpeg") => "jpg",
            _ => anyhow::bail!("Unexpected fixture format"),
        };
        let output = backend.published_file(id).await?;
        let title = detail["title"].as_str().context("document title")?;
        ensure!(output == backend.root.join("modified").join(format!("{title}.{ext}")));
        let link = std::fs::read_link(&output)?;
        ensure!(link.is_relative() && link.starts_with("../originals"));
        ensure!(output.metadata()?.permissions().readonly());
        ensure!(std::fs::read(&output)? == doc.bytes);
        for variant in ["source", "original", "modified"] {
            let body = backend
                .get(&format!("{path}/file?variant={variant}"))
                .send()
                .await?
                .error_for_status()?
                .bytes()
                .await?;
            ensure!(body.as_ref() == doc.bytes);
        }
        ensure!(
            backend
                .get(&format!("{path}/file?variant=invalid"))
                .send()
                .await?
                .status()
                == 400
        );
        if !doc.title.is_empty() {
            ensure!(detail["title"] == doc.title);
        }
        let download = backend
            .get(&format!("{path}/file"))
            .send()
            .await?
            .error_for_status()?;
        ensure!(download.status() == 200);
        ensure!(download.headers()["accept-ranges"] == "bytes");
        ensure!(download.headers()["content-length"].to_str()? == doc.bytes.len().to_string());
        ensure!(!download.headers().contains_key("content-range"));
        ensure!(download.headers()["content-disposition"]
            .to_str()?
            .starts_with("attachment;"));
        ensure!(download.bytes().await?.as_ref() == doc.bytes);
        let thumb = backend
            .get(&format!("{path}/thumbnail?width=96"))
            .send()
            .await?
            .error_for_status()?;
        ensure!(image::guess_format(&thumb.bytes().await?)? == image::ImageFormat::Jpeg);
        let images = detail["images"].as_array().context("images")?;
        ensure!(detail["content"] == doc.record["markdown"]);
        ensure!(images.len() == doc.record["figures"].as_array().unwrap().len());
        for (i, image) in images.iter().enumerate() {
            let image_id = image["id"].as_i64().context("image ID")?;
            let response = backend
                .get(&format!("{path}/images/{image_id}"))
                .send()
                .await?
                .error_for_status()?;
            ensure!(response.headers()["content-type"] == "image/png");
            let bytes = response.bytes().await?;
            let decoded = image::load_from_memory(&bytes)?;
            ensure!(decoded.width() == image["width"] && decoded.height() == image["height"]);
            let expected: Vec<u8> =
                serde_json::from_value(doc.record["figures"][i]["png"].clone())?;
            ensure!(bytes.as_ref() == expected, "changed PNG bytes");
            let other = if id == lib.ids["january"] {
                lib.ids["bicycle"]
            } else {
                lib.ids["january"]
            };
            ensure!(
                backend
                    .get(&format!("/documents/{other}/images/{image_id}"))
                    .send()
                    .await?
                    .status()
                    == 404
            );
            available += 1;
        }
        details.push(
            json!({"title":detail["title"],"mime":detail["mime"],"pages":detail["pages"],
            "page_ranges":detail["page_ranges"],
            "images":detail["images"],"snippet":detail["snippet"]}),
        );
    }
    download_ranges(lib).await?;
    let runtime = &lib.runtime;
    let input_count = runtime.embeddings.calls.lock().unwrap().len();
    ensure!(
        input_count == 6,
        "unexpected passage count after setup: {input_count}"
    );
    insta::assert_json_snapshot!("documents", details);
    let db = backend.db()?;
    let unique: i64 = db.query_row(
        "SELECT count(DISTINCT sha256) FROM document_images",
        [],
        |r| r.get(0),
    )?;
    ensure!(available == 3 && unique == 2, "missing shared PNG");
    let mut chunks = db.prepare(
        "SELECT ordinal,context,text FROM document_chunks WHERE document_id=? ORDER BY ordinal",
    )?;
    let table = chunks
        .query_map([lib.ids["ledger"]], |r| {
            let text: String = r.get(2)?;
            let context: String = r.get(1)?;
            Ok(json!({
                "ordinal": r.get::<_, i64>(0)?,
                "context": context,
                "first": text.lines().next(),
                "last": text.lines().last(),
                "chars": text.chars().count() + context.chars().count()
            }))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    ensure!(table.len() > 1 && table.iter().all(|c| c["chars"].as_u64().unwrap() <= 1500));
    insta::assert_json_snapshot!("table_chunks", table);
    ensure!(backend.get("/documents/9999").send().await?.status() == 404);
    ensure!(backend.get("/documents?limit=0").send().await?.status() == 400);
    ensure!(
        backend
            .get("/documents")
            .header("sec-fetch-site", "cross-site")
            .send()
            .await?
            .status()
            == 403
    );
    let invalid = backend
        .http
        .post(format!("{}/documents", backend.url))
        .multipart(Form::new().part("file", Part::bytes(b"invalid".to_vec())))
        .send()
        .await?;
    ensure!(invalid.status() == StatusCode::UNSUPPORTED_MEDIA_TYPE);
    backend.audit()?;
    println!("ok   documents, downloads, previews and {available} OCR images");
    Ok(())
}

async fn download_ranges(lib: &Library) -> Result<()> {
    let backend = &lib.backend;
    let pdf = &lib.doc("ledger").bytes;
    let size = pdf.len();
    let path = format!("/documents/{}", lib.ids["ledger"]);
    let detail = backend.json(&path).await?;
    let revision = detail["revision"].as_str().context("file revision")?;
    let file = format!("{path}/file?revision={revision}");
    let get = |range: &str| backend.get(&file).header("range", range);

    // HEAD reports the entire representation even when sent a Range header.
    let head = backend
        .http
        .head(format!("{}{file}", backend.url))
        .header("range", "bytes=0-4")
        .send()
        .await?;
    ensure!(head.status() == 200 && head.headers()["accept-ranges"] == "bytes");
    ensure!(head.headers()["content-length"].to_str()? == size.to_string());
    ensure!(!head.headers().contains_key("content-range"));
    let name = head.headers()["content-disposition"].clone();
    ensure!(head.bytes().await?.is_empty());

    for (spec, expected) in [
        ("bytes=0-0", 0..1),
        ("BYTES=0012-0031", 12..32),
        ("bytes=129-", 129..size),
        ("bytes=-19", size - 19..size),
        ("bytes=87-18446744073709551616", 87..size),
        ("bytes=-999999", 0..size),
    ] {
        let partial = get(spec).send().await?;
        ensure!(partial.status() == 206, "range {spec}");
        let headers = partial.headers();
        ensure!(headers["accept-ranges"] == "bytes");
        ensure!(headers["content-type"] == "application/pdf");
        ensure!(headers["content-disposition"] == name);
        ensure!(headers["cache-control"] == "private, no-store");
        ensure!(headers["content-length"].to_str()? == expected.len().to_string());
        ensure!(
            headers["content-range"].to_str()?
                == format!("bytes {}-{}/{size}", expected.start, expected.end - 1)
        );
        ensure!(
            partial.bytes().await?.as_ref() == &pdf[expected],
            "range {spec}"
        );
    }
    for spec in [
        format!("bytes={size}-"),
        "bytes=10-4".into(),
        "bytes=-0".into(),
        "bytes=18446744073709551616-".into(),
    ] {
        let response = get(&spec).send().await?;
        ensure!(response.status() == 416, "range {spec}");
        ensure!(response.headers()["accept-ranges"] == "bytes");
        ensure!(response.headers()["content-range"].to_str()? == format!("bytes */{size}"));
        ensure!(response.headers()["content-length"] == "0");
        ensure!(response.bytes().await?.is_empty());
    }
    for request in [
        get("items=0-4"),
        get("bytes=invalid"),
        get("bytes=0-4,20-30"),
        get("bytes=0-4").header("range", "bytes=20-30"),
        get("bytes=0-4").header("if-range", "\"older\""),
    ] {
        let response = request.send().await?;
        ensure!(response.status() == 200 && !response.headers().contains_key("content-range"));
        ensure!(response.bytes().await?.as_ref() == pdf.as_slice());
    }
    // A stale revision must never reveal even the size of the replacement.
    let stale = backend
        .get(&format!("{path}/file?revision=stale"))
        .header("range", "bytes=-0")
        .send()
        .await?;
    ensure!(stale.status() == 409 && !stale.headers().contains_key("content-range"));
    Ok(())
}

pub async fn search(lib: &Library) -> Result<()> {
    let backend = &lib.backend;
    let mut results = Vec::new();
    let names = |response: &Value| {
        response["documents"]
            .as_array()
            .unwrap()
            .iter()
            .map(|d| {
                lib.ids
                    .iter()
                    .find(|(_, id)| d["id"] == **id)
                    .unwrap()
                    .0
                    .clone()
            })
            .collect::<Vec<_>>()
    };
    let mut first = Vec::new();
    for (q, expected) in [
        ("March electricity", "march"),
        ("bike brake adjustment", "bicycle"),
        ("lodging Lisbon", "hotel"),
        ("Orchard Power Invoice", "january"),
        ("Rain gauge", "ledger"),
    ] {
        let row = backend.search(json!({"q":q, "semantic":true})).await?;
        ensure!(
            row.get("types").is_none()
                && row["documents"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .all(|d| d.get("type").is_none() && d["collection_ids"] == json!([]))
        );
        let ordered = names(&row);
        ensure!(
            ordered.first().is_some_and(|name| name == expected),
            "query {q:?}: {ordered:?}"
        );
        let hit = &row["documents"][0];
        let detail = backend.json(&format!("/documents/{}", hit["id"])).await?;
        ensure!(hit["detail_revision"] == detail["detail_revision"]);
        let content = detail["content"].as_str().context("transcript")?;
        let snippet = hit["snippet"].as_str().context("preview")?;
        let range: std::ops::Range<usize> = serde_json::from_value(hit["snippet_range"].clone())?;
        ensure!(!range.is_empty() && range.end <= content.chars().count());
        let marked: String = content
            .chars()
            .skip(range.start)
            .take(range.len())
            .collect();
        ensure!(snippet.ends_with(&marked));
        if expected == "march" {
            // A title in the preview consumes no OCR offsets.
            ensure!(range.start == 0 && snippet == format!("Orchard Power March\n{marked}"));
        }
        if expected == "ledger" {
            let page = &detail["page_ranges"][1];
            ensure!(range.start >= page["start"].as_u64().context("page start")? as usize);
            ensure!(marked == snippet && marked.contains("Rain gauge"));
        }
        first.push(json!({"q":q,"first":ordered[0]}));
        ensure!(ordered.len() == lib.docs.len());
        let range = backend
            .search(json!({"q":q, "semantic":true, "offset":1, "limit":2}))
            .await?;
        ensure!(ordered[1..3] == names(&range));
        results.push(json!({"q":q,"matches":ordered,"snippet":row["documents"][0]["snippet"]}));
    }
    insta::assert_json_snapshot!("top_matches", first);
    let runtime = &lib.runtime;
    let reranks = runtime.reranks.calls.lock().unwrap().clone();
    ensure!(reranks.len() == 10 && reranks.as_chunks::<2>().0.iter().all(|p| p[0] == p[1]));
    for q in ["AC-105", "doesnotexist"] {
        let filter = json!({"q":q});
        let row = backend.search(filter.clone()).await?;
        results.push(json!({"filter":filter,"matches":names(&row),"total":row["total"]}));
    }
    for url in ["?sort=title", "?ids=2,4&sort=title", "?collection=9999"] {
        let row = backend.json(&format!("/documents{url}")).await?;
        results.push(json!({"filter":url,"matches":names(&row),"total":row["total"]}));
    }
    insta::assert_json_snapshot!("search", results);
    search_privacy(lib).await?;
    println!("ok   keyword and semantic search, ranked results and range queries");
    Ok(())
}

async fn rejected_search(request: reqwest::RequestBuilder) -> Result<()> {
    let response = request.send().await?;
    ensure!(
        response.status() == 400,
        "unexpected search status {}",
        response.status()
    );
    ensure!(response.headers()["cache-control"] == "private, no-store");
    let error = response.json::<Value>().await?;
    ensure!(error["detail"].is_string() && !error.to_string().contains("private_probe"));
    Ok(())
}

async fn search_privacy(lib: &Library) -> Result<()> {
    let app = &lib.backend;
    let base = app.url.strip_suffix(API_PREFIX).context("API root")?;
    let body = json!({"q":"  +\"VIOLET-71\"&%#? 🪴  "});
    for prefix in [API_PREFIX, "/api"] {
        let documents = format!("{base}{prefix}/documents");
        let endpoint = format!("{documents}/search");
        let response = app.http.post(&endpoint).json(&body).send().await?;
        ensure!(response.status() == 200 && response.url().as_str() == endpoint);
        ensure!(response.headers()["cache-control"] == "private, no-store");
        let page = response.json::<Value>().await?;
        ensure!(page["total"] == 1 && page["documents"][0]["id"] == lib.ids["bicycle"]);

        // Refuse URL-based search even if a valid body is also present.
        for request in [
            app.http.get(format!("{documents}?q=private_probe")),
            app.http.get(format!("{documents}?%71=private_probe")),
            app.http.get(format!("{documents}?q=")),
            app.http.get(format!("{documents}?semantic=true")),
            app.http.get(format!("{documents}?semantic=false")),
            app.http.get(format!("{documents}?semantic=")),
            app.http
                .post(format!("{endpoint}?q=private_probe"))
                .json(&body),
            app.http.post(format!("{endpoint}?limit=1")).json(&body),
        ] {
            rejected_search(request).await?;
        }
    }
    let post = || app.http.post(format!("{}/documents/search", app.url));
    rejected_search(post().form(&[("q", "private_probe")])).await?;
    for body in [
        r#"{"q":"private_probe""#.to_owned(),
        format!(r#"{{"q":"private_probe"{}}}"#, " ".repeat(64 * 1024)),
    ] {
        rejected_search(post().header("content-type", "application/json").body(body)).await?;
    }
    for invalid in [
        json!({}),
        json!(["private_probe"]),
        json!({"q":null}),
        json!({"q":" \n\t "}),
        json!({"q":"界".repeat(257)}),
        json!({"q":format!(" {}", "界".repeat(256))}),
        json!({"q":"private_probe", "extra":true}),
        json!({"q":"private_probe", "ids":"1".repeat(8193)}),
        json!({"q":"April", "semantic":"private_probe"}),
        json!({"q":"private_probe", "collection":0}),
        json!({"q":"private_probe", "offset":-1}),
        json!({"q":"private_probe", "limit":101}),
        json!({"q":"private_probe", "sort":"private_probe"}),
    ] {
        rejected_search(app.search_request(invalid)).await?;
    }
    // OpenAPI maxLength counts characters in the submitted string, not UTF-8 bytes.
    app.search(json!({"q": "界".repeat(256)})).await?;
    app.search(json!({"q":"private_probe","semantic":true}))
        .await?;
    let log = std::fs::read_to_string(app.root.join("backend.log"))?;
    ensure!(!log.contains("private_probe"), "search term in backend log");
    Ok(())
}

pub async fn metrics(lib: &Library) -> Result<()> {
    let backend = &lib.backend;
    let endpoint = format!("{}/metrics/search", backend.url);
    for ms in [50, 10, 40, 30, 20] {
        let sent = backend
            .http
            .post(&endpoint)
            .json(&json!({"duration_ms":ms}))
            .send()
            .await?;
        ensure!(sent.status() == 204);
    }
    for invalid in [
        json!({"duration_ms":-1}),
        json!({"duration_ms":4,"query":"sensitive"}),
    ] {
        ensure!(
            backend
                .http
                .post(&endpoint)
                .json(&invalid)
                .send()
                .await?
                .status()
                == 400
        );
    }
    let report = backend.json("/metrics").await?;
    ensure!(report["unit"] == "ms" && report["pending_chunks"] == 0);
    let rows = report["metrics"].as_array().context("metrics")?;
    ensure!(rows.len() == 5);
    for row in rows {
        ensure!(row["count"].as_u64().is_some_and(|v| v > 0));
        let mut prev = 0.0;
        for field in ["p25", "p50", "p75", "p90", "p99"] {
            let ms = row[field].as_f64().context("missing percentile")?;
            ensure!(ms.is_finite() && ms >= prev);
            prev = ms;
        }
    }
    insta::assert_json_snapshot!(
        "search_metrics",
        rows.iter().find(|r| r["name"] == "search").unwrap()
    );
    println!("ok   latency samples, percentiles and privacy");
    Ok(())
}

// Probe each router without mutating documents. Axum advertises all allowed
// methods on a rejected OPTIONS request, including implicit HEAD for GET.
async fn check_routes(app: &Backend, base: &str, path: &str, item: &Value) -> Result<()> {
    let suffix = path
        .strip_prefix(API_PREFIX)
        .filter(|s| s.starts_with('/'))
        .context("Expected a versioned Core API path")?;
    let concrete = suffix
        .split('/')
        .map(|part| if part.starts_with('{') { "1" } else { part })
        .collect::<Vec<_>>()
        .join("/");
    let mut expected = item
        .as_object()
        .context("path operations")?
        .iter()
        .filter(|(_, op)| op["operationId"].is_string())
        .map(|(method, _)| method.to_uppercase())
        .collect::<Vec<_>>();
    expected.sort();
    for prefix in [API_PREFIX, "/api"] {
        let url = format!("{base}{prefix}{concrete}");
        let reply = app
            .http
            .request(reqwest::Method::OPTIONS, &url)
            .send()
            .await?;
        ensure!(
            reply.url().as_str() == url && reply.status() == StatusCode::METHOD_NOT_ALLOWED,
            "Missing or redirected route {url}"
        );
        let mut methods = reply
            .headers()
            .get(reqwest::header::ALLOW)
            .context("Allow")?
            .to_str()?
            .split(',')
            .map(str::trim)
            .filter(|m| *m != "HEAD")
            .collect::<Vec<_>>();
        methods.sort_unstable();
        ensure!(methods == expected, "Wrong methods for {url}: {methods:?}");
    }
    Ok(())
}

// The local listener publishes only the document API and its public schema,
// even if a stale private schema remains on disk after an upgrade.
async fn routes(app: &Backend) -> Result<()> {
    let docs = app.root.join("api/dist");
    std::fs::create_dir_all(&docs)?;
    let public = include_str!("../../../api/core.json");
    std::fs::write(docs.join("core.json"), public)?;
    std::fs::write(docs.join("ai.json"), r#"{"stale":true}"#)?;
    let base = app.url.strip_suffix(API_PREFIX).context("API root")?;
    let schema = app
        .http
        .get(format!("{base}/docs/core.json"))
        .send()
        .await?
        .error_for_status()?
        .json::<Value>()
        .await?;
    ensure!(schema == serde_json::from_str::<Value>(public)?);
    ensure!(schema["info"]["version"]
        .as_str()
        .is_some_and(|v| v.starts_with("4.")));
    let search = &schema["paths"]["/api/v1/documents/search"]["post"];
    ensure!(
        search["operationId"] == "searchDocuments" && search["requestBody"]["required"] == true
    );
    let body = &search["requestBody"]["content"]["application/json"]["schema"];
    let body = match body["$ref"].as_str() {
        Some(reference) => schema
            .pointer(reference.trim_start_matches('#'))
            .context("search body schema")?,
        None => body,
    };
    ensure!(body["required"] == json!(["q"]) && body["properties"]["q"]["maxLength"] == 256);
    let mut operations = std::collections::BTreeMap::new();
    for (path, item) in schema["paths"].as_object().context("public paths")? {
        check_routes(app, base, path, item).await?;
        for (method, operation) in item.as_object().context("path operations")? {
            let Some(id) = operation["operationId"].as_str() else {
                continue;
            };
            let mut parameters = Vec::new();
            for parameter in operation["parameters"].as_array().into_iter().flatten() {
                let name = parameter["name"].as_str().context("parameter name")?;
                let required = if parameter["required"] == true {
                    "!"
                } else {
                    ""
                };
                parameters.push(format!("{name}{required}"));
            }
            parameters.sort();
            let signature = format!(
                "{} {path} ({})",
                method.to_uppercase(),
                parameters.join(", ")
            );
            ensure!(operations.insert(id, signature).is_none());
        }
    }
    insta::assert_json_snapshot!("public_v4_operations", operations);
    let query = "/documents?sort=title&limit=2";
    let old = app
        .http
        .get(format!("{base}/api{query}"))
        .send()
        .await?
        .error_for_status()?;
    ensure!(old.headers()["cache-control"] == "private, no-store");
    ensure!(old.json::<Value>().await? == app.json(query).await?);
    ensure!(
        app.http
            .get(format!("{base}/api/v2/documents"))
            .send()
            .await?
            .status()
            == 404
    );
    ensure!(
        app.http
            .get(format!("{base}/docs/ai.json"))
            .send()
            .await?
            .status()
            == 404
    );
    for prefix in ["/v1", API_PREFIX, "/api"] {
        for path in ["ocr", "title", "embeddings", "rerank", "chat/completions"] {
            let response = app
                .http
                .post(format!("{base}{prefix}/{path}"))
                .send()
                .await?;
            ensure!(
                matches!(response.status().as_u16(), 404 | 405),
                "unintended route {prefix}/{path}"
            );
        }
        ensure!(
            app.http
                .get(format!("{base}{prefix}/embeddings/model"))
                .send()
                .await?
                .status()
                == 404
        );
    }
    Ok(())
}

// Inspect the persisted vectors because their values and source model are
// intentionally absent from public document payloads.
pub(super) fn vectors(app: &Backend, model: &str, dimensions: usize) -> Result<()> {
    let db = app.db()?;
    let mut chunks = db.prepare("SELECT model,vector FROM document_chunks")?;
    let mut rows = chunks.query([])?;
    let mut count = 0;
    while let Some(row) = rows.next()? {
        let id: String = row.get(0)?;
        let bytes: Vec<u8> = row.get(1)?;
        ensure!(id == model, "unexpected stored model {id}");
        ensure!(bytes.len() == dimensions * 4, "unexpected width for {id}");
        let norm = bytes
            .as_chunks::<4>()
            .0
            .iter()
            .map(|chunk| f64::from(f32::from_le_bytes(*chunk)).powi(2))
            .sum::<f64>();
        ensure!((norm - 1.).abs() < 1e-5, "non-unit vector");
        count += 1;
    }
    ensure!(count > 0);
    Ok(())
}

pub async fn models(lib: &Library) -> Result<()> {
    routes(&lib.backend).await?;
    vectors(&lib.backend, "qwen3-embedding-0.6b/last-l2-v1", 1024)?;
    embedding_upgrade(lib).await?;
    let app = Backend::start(lib.root.join("labels"), &lib.runtime.url).await?;
    let doc = lib.doc("hotel");
    let mut titles = Vec::new();
    for content in [
        "Introduction\n## Report",
        "| Amount |\n| --- |\n| 30 |",
        "![logo](imgs/input/a.png)",
        "<img src=\"logo\">",
    ] {
        lib.fixtures(&[(doc.key(), json!({"pages":1,"markdown":content}))])?;
        let id = app.upload(doc).await?;
        app.wait(1, 10).await?;
        let detail = app.json(&format!("/documents/{id}")).await?;
        ensure!(detail["content"] == content);
        titles.push(detail["title"].clone());
        app.delete(id).await?;
    }
    lib.fixtures(&[])?;
    insta::assert_json_snapshot!("titles", titles);

    let late = format!(
        "## Instructions\n{}# Final inspection\n",
        "Note\n".repeat(32)
    );
    lib.fixtures(&[(doc.key(), json!({"pages":1,"markdown":late}))])?;
    let id = app.upload(doc).await?;
    app.wait(1, 10).await?;
    ensure!(app.json(&format!("/documents/{id}")).await?["title"] == "Final inspection");
    app.delete(id).await?;
    lib.fixtures(&[])?;

    // Independent listeners make it observable if a request, alias or
    // credential leaks across roles. The fourth role is checked in recognition.
    let embeddings = models::start().await?;
    let reranker = models::start().await?;
    let metadata = models::start().await?;
    let configured = Backend::configured(
        lib.root.join("configured"),
        &lib.runtime.url,
        &[
            ("LOOM_AI_URL", "http://127.0.0.1:0"),
            ("LOOM_EMBEDDING_URL", &embeddings.url),
            ("LOOM_EMBEDDING_MODEL", "fixture-embedding"),
            ("LOOM_EMBEDDING_QUERY_PREFIX", models::PREFIX),
            ("LOOM_EMBEDDING_API_KEY", "synthetic-embedding"),
            ("LOOM_RERANK_URL", &reranker.url),
            ("LOOM_RERANK_MODEL", "fixture-rerank"),
            ("LOOM_RERANK_API_KEY", "synthetic-rerank"),
            ("LOOM_METADATA_URL", &metadata.url),
            ("LOOM_METADATA_MODEL", "fixture-title"),
            ("LOOM_METADATA_API_KEY", "synthetic-title"),
        ],
    )
    .await?;
    let hotel = configured.upload(doc).await?;
    let march = configured.upload(lib.doc("march")).await?;
    configured.wait(2, 10).await?;
    let detail = configured.json(&format!("/documents/{hotel}")).await?;
    ensure!(detail["title"] == "Fictional account summary");
    ensure!(
        configured.json(&format!("/documents/{march}")).await?["title"] == lib.doc("march").title
    );
    ensure!(metadata
        .metadata
        .calls
        .lock()
        .unwrap()
        .iter()
        .any(|r| r["messages"][1]["content"] == detail["content"]));
    let search = configured
        .search(json!({"q":"Lodging", "semantic":true}))
        .await?;
    ensure!(search["total"] == 2 && search["documents"][0]["id"] == hotel);
    ensure!(
        embeddings.embeddings.calls.lock().unwrap().last()
            == Some(&format!("{}lodging", models::PREFIX))
    );
    ensure!(reranker.reranks.calls.lock().unwrap().len() == 1);

    // Both a prefix and a head/tail split would miss the identifying block.
    let scan = lib.doc("bicycle");
    // Give the selector more than its entire budget in distinct paragraphs.
    // Removing repeated lines alone must not make this case pass.
    let clause = "General terms and conditions — customer copy. ".repeat(12);
    let terms = ('A'..='Z')
        .map(|letter| format!("Clause {letter}. {clause}\n\n"))
        .collect::<String>();
    ensure!(terms.len() > 12_000);
    // The last printed date crosses a passage boundary. The first two
    // dates have the same label and must remain distinct.
    let text = format!(
        "## Instructions\n\n{terms}# Annual pass renewal\nIssuer: Maple Transit\n\n\
         Issue date:\n\n2025-09-17\n\nIssue date:\n\n2026-09-17\n\n\
         {}Issue date: 17 December 2026\n\n{terms}End.",
        "x ".repeat(374)
    );
    lib.fixtures(&[(scan.key(), json!({"pages":1,"markdown":text}))])?;
    let id = configured.upload(scan).await?;
    configured.wait(3, 10).await?;
    lib.fixtures(&[])?;
    ensure!(configured.json(&format!("/documents/{id}")).await?["content"] == text);
    {
        let requests = metadata.metadata.calls.lock().unwrap();
        let excerpt = requests.last().context("title request")?["messages"][1]["content"]
            .as_str()
            .context("OCR excerpt")?;
        ensure!(excerpt.len() <= 12_000 && excerpt.contains("[…]"));
        let (before, after) = excerpt
            .split_once("Maple Transit")
            .context("missing issuer")?;
        ensure!(before.contains("Annual pass renewal"));
        ensure!(after.contains("Issue date:\n\n2025-09-17\n\nIssue date:\n\n2026-09-17"));
        ensure!(after.contains("Issue date: 17 December 2026"));
    }
    configured.delete(id).await?;
    vectors(&configured, "fixture-embedding/l2-v1", 2560)?;
    configured.audit()?;
    let root = configured.root.clone();
    configured.stop();
    // Interrupt an upgrade before the first confirmed vector. Roll back
    // without calling the original model or discarding its existing index.
    let replacement = models::start().await?;
    let pending = replacement.embeddings.pause_next();
    let switching = Backend::start(root.clone(), &replacement.url).await?;
    let mut blocked = tokio::time::timeout(Duration::from_secs(5), pending).await??;
    ensure!(switching.json("/metrics").await?["pending_chunks"] == 2);
    vectors(&switching, "fixture-embedding/l2-v1", 2560)?;
    switching.stop();
    tokio::time::timeout(Duration::from_secs(3), blocked.closed()).await?;
    let restored = Backend::configured(
        root,
        &replacement.url,
        &[
            ("LOOM_EMBEDDING_MODEL", "qwen3-embedding-4b"),
            ("LOOM_EMBEDDING_ID", "fixture-embedding/l2-v1"),
        ],
    )
    .await?;
    restored.wait(2, 10).await?;
    ensure!(replacement.embeddings.calls.lock().unwrap().len() == 1);
    vectors(&restored, "fixture-embedding/l2-v1", 2560)?;
    restored.audit()?;
    println!("ok   private routes, generated titles, role credentials and normalized model-specific vectors");
    Ok(())
}

fn counts(report: &Value, role: &str) -> Result<u64> {
    report["metrics"]
        .as_array()
        .context("metrics")?
        .iter()
        .find(|r| r["name"] == role)
        .and_then(|row| row["count"].as_u64())
        .context("missing sample count")
}

async fn embedding_upgrade(lib: &Library) -> Result<()> {
    let root = lib.root.join("embedding-upgrade");
    let runtime = models::start().await?;
    let app = Backend::configured(
        root.clone(),
        &runtime.url,
        &[("LOOM_EMBEDDING_MODEL", "qwen3-embedding-4b")],
    )
    .await?;
    let hotel = app.upload(lib.doc("hotel")).await?;
    app.upload(lib.doc("march")).await?;
    app.wait(2, 10).await?;
    vectors(&app, "qwen3-embedding-4b/last-l2-v1", 2560)?;
    let before = app.json("/metrics").await?;
    app.stop();

    // The new query vector cannot match old chunks. BM25 can still return
    // the original document while both replacement jobs are pending.
    let first = runtime.embeddings.pause_next();
    let app = Backend::start(root.clone(), &runtime.url).await?;
    let first = tokio::time::timeout(Duration::from_secs(5), first).await??;
    vectors(&app, "qwen3-embedding-4b/last-l2-v1", 2560)?;
    ensure!(app.json("/metrics").await?["pending_chunks"] == 2);
    let hits = app.search(json!({"q":"Lisbon", "semantic":true})).await?;
    ensure!(
        hits["indexed_chunks"] == 0 && hits["total"] == 1 && hits["documents"][0]["id"] == hotel
    );
    let hit = &hits["documents"][0];
    let range: std::ops::Range<usize> = serde_json::from_value(hit["snippet_range"].clone())?;
    let detail = app.json(&format!("/documents/{hotel}")).await?;
    let marked: String = detail["content"]
        .as_str()
        .context("transcript")?
        .chars()
        .skip(range.start)
        .take(range.len())
        .collect();
    ensure!(marked.contains("Lisbon") && hit["snippet"] == marked);
    ensure!(
        runtime.embeddings.calls.lock().unwrap().last()
            == Some(&format!("{}lisbon", models::PREFIX))
    );

    // Persist the first replacement, then crash while the second is in flight.
    let second = runtime.embeddings.pause_next();
    ensure!(first.send(()).is_ok());
    let mut second = tokio::time::timeout(Duration::from_secs(5), second).await??;
    ensure!(app.json("/metrics").await?["pending_chunks"] == 1);
    app.stop();
    tokio::time::timeout(Duration::from_secs(3), second.closed()).await?;
    let calls = runtime.embeddings.calls.lock().unwrap().len();
    let resumed = Backend::start(root, &runtime.url).await?;
    resumed.wait(2, 10).await?;
    vectors(&resumed, "qwen3-embedding-0.6b/last-l2-v1", 1024)?;
    {
        let inputs = runtime.embeddings.calls.lock().unwrap();
        ensure!(inputs.len() == calls + 1 && inputs[calls] == inputs[calls - 1]);
    }
    let after = resumed.json("/metrics").await?;
    for role in ["ocr", "metadata"] {
        ensure!(counts(&after, role)? == counts(&before, role)?);
    }
    let hits = resumed
        .search(json!({"q":"lodging", "semantic":true}))
        .await?;
    ensure!(
        hits["indexed_chunks"] == 2 && hits["total"] == 2 && hits["documents"][0]["id"] == hotel
    );
    resumed.audit()?;
    println!("ok   4B to 0.6B reindex, lexical fallback and resume without repeating OCR or finished vectors");
    Ok(())
}

pub async fn fallbacks(lib: &Library) -> Result<()> {
    let runtime = &lib.runtime;
    let app = &lib.backend;
    for invalid in [
        &runtime.embeddings.fail,
        &runtime.embeddings.malformed,
        &runtime.embeddings.wrong_model,
    ] {
        let before = counts(&app.json("/metrics").await?, "embedding")?;
        let reranks = runtime.reranks.calls.lock().unwrap().len();
        invalid.store(true, Ordering::SeqCst);
        let hits = app
            .search(json!({"q":"VIOLET-71", "semantic":true}))
            .await?;
        invalid.store(false, Ordering::SeqCst);
        ensure!(hits["total"] == 1 && hits["documents"][0]["id"] == lib.ids["bicycle"]);
        ensure!(runtime.reranks.calls.lock().unwrap().len() == reranks);
        ensure!(counts(&app.json("/metrics").await?, "embedding")? == before);
    }
    for invalid in [&runtime.reranks.fail, &runtime.reranks.malformed] {
        let before = counts(&app.json("/metrics").await?, "rerank")?;
        let calls = runtime.reranks.calls.lock().unwrap().len();
        invalid.store(true, Ordering::SeqCst);
        let hits = app.search(json!({"q":"lodging", "semantic":true})).await?;
        invalid.store(false, Ordering::SeqCst);
        ensure!(hits["total"] == lib.docs.len() && hits["documents"][0]["id"] == lib.ids["hotel"]);
        ensure!(runtime.reranks.calls.lock().unwrap().len() == calls + 1);
        ensure!(counts(&app.json("/metrics").await?, "rerank")? == before);
    }
    let log = std::fs::read_to_string(app.root.join("backend.log"))?;
    for role in ["Embedding", "Reranker"] {
        ensure!(
            log.lines()
                .any(|line| line.contains(role) && line.contains("503")),
            "missing {role} outage status"
        );
    }
    ensure!(!log.contains(&runtime.url), "provider URL in search logs");
    println!("ok   search fallback on unavailable models, wrong vector dimensions and duplicate result indices");
    Ok(())
}
