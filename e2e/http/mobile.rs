//! Exercise the optional device listener with fresh keys and a disposable library.
use crate::{
    corpus::Document,
    harness::{isolated, until, Backend, Library, API_PREFIX, BINARY},
};
use anyhow::{ensure, Context, Result};
use rcgen::{
    BasicConstraints, CertificateParams, CertifiedIssuer, DnType, ExtendedKeyUsagePurpose, IsCa,
    KeyPair, KeyUsagePurpose,
};
use reqwest::{
    header::{AUTHORIZATION, WWW_AUTHENTICATE},
    multipart::{Form, Part},
    Certificate, Client, RequestBuilder, Response,
};
use serde::Deserialize;
use serde_json::{json, Value};
use std::{
    fs,
    path::Path,
    time::{Duration, SystemTime},
};

#[derive(Deserialize)]
struct Device {
    id: i64,
    name: String,
    token: String,
}

// Keep the one-time credential in memory, out of fixture logs and snapshots.
fn device(root: &Path, args: &[&str]) -> Result<Vec<u8>> {
    let output = isolated(BINARY, root).arg("device").args(args).output()?;
    ensure!(output.status.success(), "device command failed");
    Ok(output.stdout)
}

fn create(root: &Path, name: &str) -> Result<Device> {
    let d: Device = serde_json::from_slice(&device(root, &["create", name])?)?;
    ensure!(d.id > 0 && d.name == name && d.token.len() >= 32);
    Ok(d)
}

pub fn simulator_token(root: &Path) -> Result<String> {
    Ok(create(root, "Loom UI tests")?.token)
}

// Use the same short-lived loopback certificate for the Rust and iOS suites.
// Keep the issuing key in memory. Only disposable simulators trust this root.
pub fn https(root: &Path) -> Result<Client> {
    let now = rcgen::date_time_ymd(1970, 1, 1)
        + SystemTime::now().duration_since(SystemTime::UNIX_EPOCH)?;
    let mut ca = CertificateParams::default();
    ca.distinguished_name
        .push(DnType::CommonName, "Loom test CA");
    ca.is_ca = IsCa::Ca(BasicConstraints::Constrained(0));
    ca.key_usages = vec![KeyUsagePurpose::KeyCertSign];
    ca.not_before = now - Duration::from_secs(300);
    ca.not_after = now + Duration::from_secs(86400);
    let mut server = CertificateParams::new(vec!["127.0.0.1".to_owned()])?;
    server.not_before = ca.not_before;
    server.not_after = ca.not_after;
    server
        .distinguished_name
        .push(DnType::CommonName, "127.0.0.1");
    server.key_usages = vec![KeyUsagePurpose::DigitalSignature];
    server.extended_key_usages = vec![ExtendedKeyUsagePurpose::ServerAuth];
    server.use_authority_key_identifier_extension = true;
    let issuer = CertifiedIssuer::self_signed(ca, KeyPair::generate()?)?;
    let key = KeyPair::generate()?;
    let cert = server.signed_by(&key, &issuer)?;

    fs::create_dir_all(root)?;
    fs::write(root.join("root.cer"), issuer.der())?;
    fs::write(root.join("cert.pem"), cert.pem())?;
    fs::write(root.join("key.pem"), key.serialize_pem())?;
    Ok(Client::builder()
        .no_proxy()
        .https_only(true)
        .tls_built_in_root_certs(false)
        .add_root_certificate(Certificate::from_der(issuer.der())?)
        .timeout(Duration::from_secs(20))
        .build()?)
}

async fn denied(req: RequestBuilder) -> Result<()> {
    let res = req.send().await?;
    ensure!(
        res.status() == 401,
        "expected authentication challenge, got {}",
        res.status()
    );
    ensure!(res
        .headers()
        .get(WWW_AUTHENTICATE)
        .is_some_and(|v| v.as_bytes().starts_with(b"Bearer")));
    Ok(())
}

fn upload(client: &Client, url: &str, doc: &Document, key: &str, title: &str) -> RequestBuilder {
    client
        .post(format!("{url}/documents"))
        .header("idempotency-key", key)
        .multipart(
            Form::new()
                .part(
                    "file",
                    Part::bytes(doc.bytes.clone()).file_name(doc.name.clone()),
                )
                .text("title", title.to_owned()),
        )
}

async fn replay(res: Response, id: i64) -> Result<Value> {
    ensure!(res.status() == 200);
    ensure!(res
        .headers()
        .get("idempotency-replayed")
        .is_some_and(|v| v == "true"));
    let doc = res.json::<Value>().await?;
    ensure!(doc["id"] == id);
    Ok(doc)
}

// Each device owns its retry key, but all uploads here share one original.
async fn check_processing(app: &Backend, receipts: usize) -> Result<()> {
    app.wait(1, 30).await?;
    let metrics = app.json("/metrics").await?;
    let ocr = metrics["metrics"]
        .as_array()
        .context("metrics")?
        .iter()
        .find(|v| v["name"] == "ocr")
        .context("OCR samples")?;
    ensure!(ocr["count"] == 1, "repeated OCR");
    ensure!(fs::read_dir(app.root.join("originals"))?.count() == 1);
    let db = app.db()?;
    ensure!(
        db.query_row(
            "SELECT count(*) FROM upload_receipts
             WHERE typeof(key_hash)='blob' AND length(key_hash)=32
               AND typeof(payload_hash)='blob' AND length(payload_hash)=32",
            [],
            |r| r.get::<_, usize>(0)
        )? == receipts
    );
    ensure!(
        db.query_row(
            "SELECT (SELECT count(*) FROM pending_uploads)+(SELECT count(*) FROM ingest_jobs)",
            [],
            |r| r.get::<_, usize>(0)
        )? == 0
    );
    app.audit()
}

fn provision(app: &Backend) -> Result<(Device, Device)> {
    let root = &app.root;
    let phone = create(root, "Field phone")?;
    let tablet = create(root, "Office tablet")?;
    ensure!(
        phone.id != tablet.id && phone.token != tablet.token,
        "credentials must be unique"
    );
    let listed: Vec<Value> = serde_json::from_slice(&device(root, &["list"])?)?;
    ensure!(listed.len() == 2);
    for d in [&phone, &tablet] {
        let row = listed
            .iter()
            .find(|r| r["id"] == d.id)
            .context("device listing")?;
        ensure!(
            row["name"] == d.name && row.get("token").is_none() && row.get("token_hash").is_none()
        );
        ensure!(!row.to_string().contains(&d.token));
    }
    let hashes: i64 = app.db()?.query_row(
        "SELECT count(*) FROM device_tokens
         WHERE typeof(token_hash)='blob' AND length(token_hash)=32",
        [],
        |r| r.get(0),
    )?;
    ensure!(hashes == 2);
    Ok((phone, tablet))
}

fn check_secrets(root: &Path, devices: &[Device]) -> Result<()> {
    for entry in fs::read_dir(root)? {
        let path = entry?.path();
        if path.is_file() {
            let bytes = fs::read(path)?;
            for d in devices {
                ensure!(
                    !bytes
                        .windows(d.token.len())
                        .any(|s| s == d.token.as_bytes()),
                    "device token persisted on disk"
                );
            }
        }
    }
    Ok(())
}

const KEY: &str = "file_07.1-~";

async fn first_upload(
    app: &Backend,
    tls: &Client,
    api: &str,
    phone: &Device,
    scan: &Document,
) -> Result<Value> {
    // A loopback peer and even explicit local Host headers never confer TLS access.
    let docs = format!("{api}/documents");
    denied(
        tls.get(&docs)
            .header("host", "localhost")
            .header("x-forwarded-for", "127.0.0.1"),
    )
    .await?;
    denied(tls.get(&docs).bearer_auth("invalid")).await?;
    denied(
        tls.get(&docs)
            .bearer_auth(&phone.token)
            .header(AUTHORIZATION, "Bearer other"),
    )
    .await?;
    denied(tls.post(&docs)).await?;
    denied(app.get("/documents").bearer_auth("invalid")).await?;
    ensure!(
        app.get("/documents")
            .header("host", "foreign.invalid")
            .send()
            .await?
            .status()
            == 403
    );

    let request = |key: &str| upload(tls, api, scan, key, "April").bearer_auth(&phone.token);
    for invalid in ["", "space here", &"a".repeat(129)] {
        ensure!(request(invalid).send().await?.status() == 400);
    }
    ensure!(
        request(KEY)
            .header("idempotency-key", "second")
            .send()
            .await?
            .status()
            == 400
    );

    // Failed PDF validation must release both the provisional file and the key.
    let mut truncated = scan.clone();
    truncated.bytes.truncate(5);
    ensure!(
        upload(tls, api, &truncated, KEY, "April")
            .bearer_auth(&phone.token)
            .send()
            .await?
            .status()
            == 400
    );

    // An app upgrade can change the path between a submission and retry.
    // Both clients must share one receipt even if their uploads race.
    let legacy = api.strip_suffix("/v1").context("versioned device API")?;
    let old = upload(tls, legacy, scan, KEY, "April").bearer_auth(&phone.token);
    let (a, b) = tokio::try_join!(request(KEY).send(), old.send())?;
    let (created, retry) = if a.status() == 201 { (a, b) } else { (b, a) };
    ensure!(created.status() == 201);
    ensure!(!created.headers().contains_key("idempotency-replayed"));
    let created = created.json::<Value>().await?;
    ensure!(created.get("upload_duplicate").is_none());
    let id = created["id"].as_i64().context("document ID")?;
    ensure!(replay(retry, id).await?.get("upload_duplicate").is_none());
    check_processing(app, 1).await?;
    let mut changed = scan.clone();
    changed.bytes.extend_from_slice(b"\n");
    for conflict in [
        upload(tls, api, scan, KEY, "May"),
        upload(tls, api, &changed, KEY, "April"),
    ] {
        ensure!(conflict.bearer_auth(&phone.token).send().await?.status() == 409);
    }
    let detail = app.json(&format!("/documents/{id}")).await?;
    let image = detail["images"][0]["id"]
        .as_i64()
        .context("missing OCR image")?;
    for path in [
        "file".to_owned(),
        "thumbnail?width=96".into(),
        format!("images/{image}"),
    ] {
        let url = format!("{docs}/{id}/{path}");
        denied(tls.get(&url)).await?;
        let bytes = tls
            .get(&url)
            .bearer_auth(&phone.token)
            .send()
            .await?
            .error_for_status()?
            .bytes()
            .await?;
        ensure!(!bytes.is_empty());
        if path == "file" {
            ensure!(bytes.as_ref() == scan.bytes);
            for prefix in [api, legacy] {
                let file = format!("{prefix}/documents/{id}/file");
                let range = || tls.get(&file).header("range", "bytes=0-4");
                denied(range()).await?;
                let part = range().bearer_auth(&phone.token).send().await?;
                ensure!(part.status() == 206 && part.url().as_str() == file);
                ensure!(part.bytes().await?.as_ref() == &scan.bytes[..5]);
            }
        }
    }
    denied(tls.delete(format!("{docs}/{id}"))).await?;
    Ok(detail)
}

// A configuration mistake must fail startup, including when only a key
// or a certificate was supplied. Keep a regression from starting a service
// indefinitely, and point the child exclusively at the fixture runtime.
async fn check_configuration(root: &Path, inference: &str) -> Result<()> {
    use crate::harness::address;
    for setting in [
        "LOOM_HTTPS_BIND",
        "LOOM_TLS_CERT",
        "LOOM_TLS_KEY",
        "invalid-pem",
    ] {
        let mut cmd = isolated(BINARY, root);
        cmd.env("LOOM_BIND", address()?)
            .env("LOOM_INFERENCE_URL", inference);
        match setting {
            "invalid-pem" => {
                cmd.env("LOOM_HTTPS_BIND", address()?)
                    .env("LOOM_TLS_CERT", root.join("cert.pem"))
                    .env("LOOM_TLS_KEY", root.join("cert.pem"));
            }
            "LOOM_HTTPS_BIND" => {
                cmd.env(setting, address()?);
            }
            _ => {
                cmd.env(setting, root.join("cert.pem"));
            }
        }
        let mut child = tokio::process::Command::from(cmd);
        child.kill_on_drop(true);
        let result = tokio::time::timeout(Duration::from_secs(5), child.output()).await??;
        let message = String::from_utf8_lossy(&result.stderr);
        let expected = if setting == "invalid-pem" {
            "TLS certificate chain"
        } else {
            "LOOM_HTTPS_BIND, LOOM_TLS_CERT and LOOM_TLS_KEY"
        };
        ensure!(
            !result.status.success() && message.contains(expected),
            "Backend failed to reject {setting}"
        );
    }
    Ok(())
}

async fn check_listeners(app: &Backend, tls: &Client, api: &str, phone: &Device) -> Result<()> {
    // Put real static files behind the local handler. Device access must
    // never serve these files, even with a valid credential.
    for (dir, path) in [("frontend/dist", "/"), ("api/dist", "/docs/")] {
        let dir = app.root.join(dir);
        fs::create_dir_all(&dir)?;
        fs::write(dir.join("index.html"), "static fixture")?;
        let local = format!("{}{path}", app.url.strip_suffix(API_PREFIX).unwrap());
        let remote = format!("{}{path}", api.strip_suffix(API_PREFIX).unwrap());
        ensure!(app.http.get(local).send().await?.text().await? == "static fixture");
        ensure!(
            tls.get(remote)
                .bearer_auth(&phone.token)
                .send()
                .await?
                .status()
                == 404
        );
    }
    denied(tls.put(format!("{api}/settings/models")).json(&json!({}))).await?;
    let search = || {
        tls.post(format!("{api}/documents/search"))
            .json(&json!({"q":"April"}))
    };
    denied(search()).await?;
    denied(
        app.search_request(json!({"q":"April"}))
            .bearer_auth("invalid"),
    )
    .await?;
    for path in ["/collections", "/metrics", "/documents", "/settings/models"] {
        let url = format!("{api}{path}");
        denied(tls.get(&url)).await?;
        let response = tls.get(&url).bearer_auth(&phone.token).send().await?;
        ensure!(
            response.status() == 200 && response.headers()["cache-control"] == "private, no-store"
        );
    }
    for request in [tls.get(format!("{api}/documents")), search()] {
        ensure!(
            request
                .bearer_auth(&phone.token)
                .header("sec-fetch-site", "cross-site")
                .send()
                .await?
                .status()
                == 403
        );
    }
    ensure!(
        app.get("/documents")
            .header("host", "[::1].invalid")
            .send()
            .await?
            .status()
            == 403
    );
    println!("ok   HTTPS configuration, protected routes and loopback-only browser access");
    Ok(())
}

async fn blocked_search(app: &Backend, tls: &Client, api: &str, phone: &Device) -> Result<()> {
    // In WAL mode a normal writer still allows readers. Hold the file
    // exclusively so the browser stalls on retrieval and the phone on auth.
    let lock = rusqlite::Connection::open(app.root.join("loom.sqlite"))?;
    lock.execute_batch("PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE;")?;
    let query = json!({"q":"April"});
    let device = || {
        tls.post(format!("{api}/documents/search"))
            .bearer_auth(&phone.token)
            .json(&query)
    };
    for request in [app.search_request(query.clone()), device()] {
        let response = request.timeout(Duration::from_millis(800)).send().await?;
        ensure!(
            response.status() == 503,
            "locked search returned {}",
            response.status()
        );
        ensure!(response.json::<Value>().await?["detail"] == "Search timed out. Please retry.");
    }
    drop(lock);
    let response = device().send().await?.error_for_status()?;
    ensure!(response.headers()["cache-control"] == "private, no-store");
    let hits = response.json::<Value>().await?;
    ensure!(hits["total"] == 1 && hits["documents"][0]["title"] == "April");
    println!(
        "ok   locked searches time out during retrieval and device authentication, then recover"
    );
    Ok(())
}

pub async fn run(lib: &Library) -> Result<()> {
    let root = lib.root.join("devices");
    let tls = https(&root)?;
    check_configuration(&root, &lib.runtime.url).await?;
    let (app, api) = Backend::start_with_tls(&root, &lib.runtime.url).await?;
    let scan = lib.doc("march");
    let (phone, tablet) = provision(&app)?;
    check_listeners(&app, &tls, &api, &phone).await?;
    let detail = first_upload(&app, &tls, &api, &phone, scan).await?;
    blocked_search(&app, &tls, &api, &phone).await?;
    let id = detail["id"].as_i64().context("document ID")?;
    app.stop();

    // Recreate the deployed one-receipt-per-document schema. The phone's
    // original key must survive migration and a second device must be able
    // to store a different key for this same file after restart.
    rusqlite::Connection::open(root.join("loom.sqlite"))?.execute_batch(
        "ALTER TABLE upload_receipts RENAME TO current_receipts;
         CREATE TABLE upload_receipts (
             device_id INTEGER NOT NULL,
             key_hash BLOB NOT NULL CHECK(length(key_hash)=32),
             payload_hash BLOB NOT NULL CHECK(length(payload_hash)=32),
             document_id INTEGER UNIQUE REFERENCES documents(id) ON DELETE SET NULL,
             PRIMARY KEY(device_id,key_hash)
         ) WITHOUT ROWID;
         INSERT INTO upload_receipts SELECT device_id,key_hash,payload_hash,document_id
             FROM current_receipts;
         DROP TABLE current_receipts;
         DELETE FROM document_fingerprints;",
    )?;

    // Simulate an interrupted original write, then replay after a hard restart.
    let name = "11111111-1111-4111-8111-111111111111.pdf";
    let orphan = root.join("originals").join(name);
    rusqlite::Connection::open(root.join("loom.sqlite"))?
        .execute("INSERT INTO pending_uploads(name) VALUES(?)", [name])?;
    fs::write(&orphan, b"partial")?;
    // A stale marker must not remove the committed original or a file
    // outside the original directory. Recover markers for absent files too.
    let original = fs::read_dir(root.join("originals"))?
        .filter_map(Result::ok)
        .find(|entry| entry.path() != orphan)
        .context("original missing")?
        .file_name();
    let marker = root.join("keep.pdf");
    fs::write(&marker, b"keep")?;
    rusqlite::Connection::open(root.join("loom.sqlite"))?.execute(
        "INSERT INTO pending_uploads(name) VALUES(?),('../keep.pdf'),('22222222-2222-4222-8222-222222222222.jpg')",
        [original.to_str().unwrap()],
    )?;
    let (app, api) = Backend::start_with_tls(&root, &lib.runtime.url).await?;
    ensure!(!orphan.exists() && fs::read(&marker)? == b"keep");
    ensure!(fs::read(root.join("originals").join(original))? == scan.bytes);
    let mut renamed = scan.clone();
    renamed.name = "retransmitted.pdf".into();
    let retry = || upload(&tls, &api, &renamed, KEY, " April ");
    let latest = replay(retry().bearer_auth(&phone.token).send().await?, id).await?;
    ensure!(latest == detail && latest["status"] == "ready");
    check_processing(&app, 1).await?;
    // New device-scoped receipts can have different payloads for the same
    // key. They reuse the original without renaming it or replaying the phone.
    let tablet_upload = || upload(&tls, &api, scan, KEY, "Tablet").bearer_auth(&tablet.token);
    let local = || upload(&app.http, &app.url, scan, KEY, "Local");
    for request in [tablet_upload(), local()] {
        let response = request.send().await?;
        ensure!(
            response.status() == 200 && !response.headers().contains_key("idempotency-replayed")
        );
        let reused: Value = response.json().await?;
        ensure!(reused["id"] == id && reused["upload_duplicate"] == true);
        ensure!(reused["title"] == "April");
    }
    for request in [tablet_upload(), local()] {
        ensure!(replay(request.send().await?, id).await?["upload_duplicate"] == true);
    }
    ensure!(retry().bearer_auth(&tablet.token).send().await?.status() == 409);
    ensure!(replay(retry().bearer_auth(&phone.token).send().await?, id).await? == detail);
    check_processing(&app, 3).await?;
    println!("ok   HTTPS device isolation, concurrent upload retries and interrupted originals");

    let url = format!("{api}/documents/{id}");
    device(&root, &["revoke", &tablet.id.to_string()])?;
    denied(tls.get(&url).bearer_auth(&tablet.token)).await?;
    ensure!(
        tls.delete(&url)
            .bearer_auth(&phone.token)
            .send()
            .await?
            .status()
            == 204
    );
    ensure!(retry().bearer_auth(&phone.token).send().await?.status() == 410);
    ensure!(local().send().await?.status() == 410);
    ensure!(app.json("/documents").await?["total"] == 0);
    until("last shared upload's image cleanup", || {
        Ok(app.audit().is_ok())
    })
    .await?;
    app.stop();

    let (app, api) = Backend::start_with_tls(&root, &lib.runtime.url).await?;
    denied(
        tls.get(format!("{api}/documents"))
            .bearer_auth(&tablet.token),
    )
    .await?;
    ensure!(
        upload(&tls, &api, scan, KEY, "April")
            .bearer_auth(&phone.token)
            .send()
            .await?
            .status()
            == 410
    );
    ensure!(
        upload(&app.http, &app.url, scan, KEY, "Local")
            .send()
            .await?
            .status()
            == 410
    );
    ensure!(app.json("/documents").await?["total"] == 0);
    app.stop();
    check_secrets(&root, &[phone, tablet])?;
    println!("ok   device revocation and deleted upload retries survive restart");
    Ok(())
}
