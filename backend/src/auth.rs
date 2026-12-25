//! Only the local CLI can issue or revoke device credentials. The remote API
//! uses a separate TLS listener, even when its peer happens to be local.
use crate::{documents::SEARCH_PATH, ranking::budget::SEARCH_WORK, App, Failure, Reply};
use anyhow::{bail, ensure, Context, Result};
use axum::{
    extract::{Request, State},
    http::{header, HeaderMap, HeaderValue, Method, StatusCode},
    middleware::Next,
    response::IntoResponse,
};
use rusqlite::{params, Connection, OptionalExtension};
use serde_json::json;
use sha2::{Digest, Sha256};

const TOKEN_PREFIX: &str = "loom_";

#[derive(Clone, Copy)]
pub enum Access {
    Loopback,
    Device,
}

// Zero is the trusted local app. SQLite never reassigns a revoked device's
// positive ID, so its receipt namespace cannot be claimed by a new device.
#[derive(Clone, Copy)]
pub struct Principal(pub i64);

#[derive(Clone, Copy)]
pub struct SearchDeadline(pub tokio::time::Instant);

pub fn init(c: &Connection) -> Result<()> {
    c.execute_batch(
        "CREATE TABLE IF NOT EXISTS device_tokens (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            name TEXT NOT NULL,
            token_hash BLOB NOT NULL UNIQUE CHECK (length(token_hash) = 32),
            created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
        );",
    )?;
    Ok(())
}

pub fn command(c: &Connection, args: &[String]) -> Result<()> {
    init(c)?;
    match args {
        [action, name] if action == "create" => {
            let name = name.trim();
            ensure!(
                (1..=100).contains(&name.chars().count()) && !name.chars().any(char::is_control),
                "Use a device name of 1 to 100 printable characters"
            );
            let mut bytes = [0; 32];
            getrandom::fill(&mut bytes)
                .map_err(|e| anyhow::anyhow!("Generate device secret: {e}"))?;
            let secret: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
            let token = format!("{TOKEN_PREFIX}{secret}");
            let digest = Sha256::digest(token.as_bytes());
            c.execute(
                "INSERT INTO device_tokens(name,token_hash) VALUES(?,?)",
                params![name, &digest[..]],
            )?;
            let id = c.last_insert_rowid();
            println!("{}", json!({"id":id,"name":name,"token":token}));
        }
        [action] if action == "list" => {
            let mut query =
                c.prepare("SELECT id,name,created_at FROM device_tokens ORDER BY id")?;
            let devices = query
                .query_map([], |row| {
                    Ok(json!({
                        "id":row.get::<_,i64>(0)?,
                        "name":row.get::<_,String>(1)?,
                        "created_at":row.get::<_,String>(2)?
                    }))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            println!("{}", json!(devices));
        }
        [action, id] if action == "revoke" => {
            let id = id.parse::<i64>().context("Expected a numeric device ID")?;
            ensure!(
                c.execute("DELETE FROM device_tokens WHERE id=?", [id])? == 1,
                "Unknown device"
            );
        }
        _ => bail!("Usage: loom device create <name> | device list | device revoke <id>"),
    }
    Ok(())
}

fn local_host(headers: &HeaderMap) -> bool {
    let mut hosts = headers.get_all(header::HOST).iter();
    let Some(host) = hosts.next().and_then(|h| h.to_str().ok()) else {
        return false;
    };
    // Compare complete names, including brackets around IPv6. A port, if
    // present, must be numeric. Never use forwarded headers for access.
    hosts.next().is_none()
        && ["localhost", "127.0.0.1", "[::1]"].iter().any(|name| {
            host.strip_prefix(name).is_some_and(|rest| {
                rest.is_empty()
                    || rest.strip_prefix(':').is_some_and(|port| {
                        port.bytes().all(|c| c.is_ascii_digit()) && port.parse::<u16>().is_ok()
                    })
            })
        })
}

fn bearer(headers: &HeaderMap) -> Option<&str> {
    let mut auth = headers.get_all(header::AUTHORIZATION).iter();
    let (scheme, value) = auth.next()?.to_str().ok()?.split_once(' ')?;
    if auth.next().is_some() || !scheme.eq_ignore_ascii_case("bearer") {
        return None;
    }
    let token = value.trim_start_matches(' ');
    let secret = token.strip_prefix(TOKEN_PREFIX)?;
    (secret.len() == 64 && secret.bytes().all(|b| b.is_ascii_hexdigit())).then_some(token)
}

pub async fn authorize(
    State((app, access)): State<(App, Access)>,
    mut request: Request,
    next: Next,
) -> Reply {
    let deadline = tokio::time::Instant::now() + SEARCH_WORK;
    let headers = request.headers();
    if headers
        .get_all("sec-fetch-site")
        .iter()
        .any(|value| value.as_bytes().eq_ignore_ascii_case(b"cross-site"))
        || (matches!(access, Access::Loopback) && !local_host(headers))
    {
        return Err(Failure(StatusCode::FORBIDDEN, "Request not allowed".into()));
    }

    let user = if matches!(access, Access::Loopback) && !headers.contains_key(header::AUTHORIZATION)
    {
        Some(Principal(0))
    } else if let Some(token) = bearer(headers) {
        // Check SQLite on every request, including on persistent connections.
        let digest = Sha256::digest(token.as_bytes());
        let searching = request.method() == Method::POST && request.uri().path() == SEARCH_PATH;
        app.read_db(searching.then_some(deadline), move |c| {
            Ok(c.query_row(
                "SELECT id FROM device_tokens WHERE token_hash=?",
                [&digest[..]],
                |row| Ok(Principal(row.get(0)?)),
            )
            .optional()?)
        })
        .await?
    } else {
        None
    };
    let Some(user) = user else {
        let mut response =
            Failure(StatusCode::UNAUTHORIZED, "Device token required".into()).into_response();
        response.headers_mut().insert(
            header::WWW_AUTHENTICATE,
            HeaderValue::from_static("Bearer realm=\"Loom\""),
        );
        return Ok(response);
    };
    request.headers_mut().remove(header::AUTHORIZATION);
    request.extensions_mut().insert(user);
    request.extensions_mut().insert(SearchDeadline(deadline));
    Ok(next.run(request).await)
}
