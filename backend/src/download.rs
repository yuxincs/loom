//! Stream immutable originals, current reader inputs or corrected downloads.
use crate::{bad, compose, files, missing, ocr, scan, App, Failure, Reply};
use anyhow::{Context, Result};
use axum::{
    body::Body,
    extract::{Path, Query, State},
    http::{header, HeaderMap, Method, Response, StatusCode},
    response::IntoResponse,
};
use rusqlite::OptionalExtension;
use serde::Deserialize;
use std::{io::SeekFrom, ops::Range};
use tokio::io::{AsyncReadExt, AsyncSeekExt};
use tokio_util::io::ReaderStream;

struct Source {
    path: String,
    mime: String,
    title: String,
    corrections: Option<String>,
    original_path: Option<String>,
}

async fn load(app: &App, id: i64, revision: Option<&str>) -> Result<Source, Failure> {
    let source = app
        .request_db(move |c| {
            c.query_row(
                "SELECT path,mime,CASE WHEN title<>'' THEN title WHEN status='processing'
                   THEN 'Processing document' ELSE 'Untitled' END,page_corrections,original_path FROM documents
                 LEFT JOIN edited_documents ON document_id=id WHERE id=?",
                [id],
                |r| Ok(Source {
                    path: r.get(0)?,
                    mime: r.get(1)?,
                    title: r.get(2)?,
                    corrections: r.get(3)?,
                    original_path: r.get(4)?,
                }),
            )
            .optional()?
            .ok_or_else(missing)
        })
        .await?;
    // Even an archive request is pinned to the current document revision.
    if revision.is_some_and(|value| {
        value != compose::revision(&source.path, source.corrections.as_deref())
    }) {
        return Err(compose::stale());
    }
    Ok(source)
}

#[derive(Deserialize)]
pub(super) struct FileQuery {
    revision: Option<String>,
    #[serde(default)]
    variant: Variant,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "lowercase")]
enum Variant {
    #[default]
    Source,
    Original,
    Modified,
}

// None means serve the full file. An empty interval means the request
// selected no bytes. HTTP positions are inclusive, Rust ranges half-open.
fn byte_range(method: Method, headers: &HeaderMap, size: u64) -> Option<Range<u64>> {
    // This endpoint has no ETag or Last-Modified to match against If-Range.
    if method != Method::GET || headers.contains_key(header::IF_RANGE) {
        return None;
    }
    let mut values = headers.get_all(header::RANGE).iter();
    let (unit, spec) = values.next()?.to_str().ok()?.split_once('=')?;
    if !unit.eq_ignore_ascii_case("bytes") || values.next().is_some() || spec.contains(',') {
        return None;
    }
    // HTTP has no digit limit. Treat positions beyond u64 as past EOF
    // and lengths beyond u64 as covering the whole file.
    fn number(s: &str) -> Option<u64> {
        if s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        Some(s.parse().unwrap_or(u64::MAX))
    }
    let (first, last) = spec.split_once('-')?;
    if first.is_empty() {
        return Some(size.saturating_sub(number(last)?)..size);
    }
    let end = if last.is_empty() {
        size
    } else {
        number(last)?.saturating_add(1).min(size)
    };
    Some(number(first)?..end)
}

pub(super) async fn get(
    State(app): State<App>,
    Path(id): Path<i64>,
    Query(q): Query<FileQuery>,
    method: Method,
    headers: HeaderMap,
) -> Reply {
    let source = load(&app, id, q.revision.as_deref()).await?;
    let (mut file, output_mime) = if matches!(q.variant, Variant::Modified) {
        files::open_modified(&app, id, source.path, &source.mime, source.corrections).await?
    } else {
        let path = if matches!(q.variant, Variant::Original) {
            source.original_path.unwrap_or(source.path)
        } else {
            source.path
        };
        let file = tokio::fs::File::open(path).await.map_err(|_| missing())?;
        (file, source.mime.clone())
    };
    let size = file.metadata().await.context("stat")?.len();
    let mut response = Response::builder().header(header::ACCEPT_RANGES, "bytes");
    let count = if let Some(bytes) = byte_range(method, &headers, size) {
        if bytes.is_empty() {
            return Ok(response
                .status(StatusCode::RANGE_NOT_SATISFIABLE)
                .header(header::CONTENT_RANGE, format!("bytes */{size}"))
                .header(header::CONTENT_LENGTH, 0)
                .body(Body::empty())
                .context("unsatisfiable range response")?);
        }
        if bytes.start != 0 {
            file.seek(SeekFrom::Start(bytes.start))
                .await
                .context("seek")?;
        }
        response = response.status(StatusCode::PARTIAL_CONTENT).header(
            header::CONTENT_RANGE,
            format!("bytes {}-{}/{size}", bytes.start, bytes.end - 1),
        );
        bytes.end - bytes.start
    } else {
        size
    };
    let name = files::filename(&source.title, &source.mime, &output_mime)
        .bytes()
        .map(|b| format!("%{b:02X}"))
        .collect::<String>();
    let stream = ReaderStream::with_capacity(file.take(count), 64 * 1024);
    Ok(response
        .header(header::CONTENT_TYPE, output_mime)
        .header(header::CONTENT_LENGTH, count)
        .header(
            header::CONTENT_DISPOSITION,
            format!("attachment; filename*=UTF-8''{name}"),
        )
        .body(Body::from_stream(stream))
        .context("file response")?)
}

#[derive(Deserialize)]
pub(super) struct Preview {
    page: Option<u32>,
    width: Option<u32>,
    revision: Option<String>,
    #[serde(default)]
    original: bool,
}

fn preview_jpeg(img: image::RgbImage, correction: (u16, f32)) -> Result<Vec<u8>> {
    let img = scan::rotate(img, correction.0, correction.1);
    let mut buf = vec![];
    image::codecs::jpeg::JpegEncoder::new_with_quality(&mut buf, 86).encode_image(&img)?;
    Ok(buf)
}

pub(super) async fn thumbnail(
    State(app): State<App>,
    Path(id): Path<i64>,
    Query(p): Query<Preview>,
) -> Reply {
    let width = p.width.unwrap_or(320);
    let page = p.page.unwrap_or(1);
    if !(32..=1600).contains(&width) || page == 0 {
        return Err(bad("Invalid preview dimensions"));
    }
    let Source {
        path,
        mime,
        corrections,
        ..
    } = load(&app, id, p.revision.as_deref()).await?;
    let correction = if p.original {
        (0, 0.)
    } else {
        ocr::PageCorrections::restore(corrections.as_deref(), u32::MAX)?.at(page)
    };
    let _permit = app.render.acquire().await.context("renderer")?;
    let bytes = if mime == "application/pdf" {
        let n = page.to_string();
        let result = tokio::process::Command::new("pdftocairo")
            .args([
                if correction == (0, 0.) {
                    "-jpeg"
                } else {
                    "-png"
                },
                "-singlefile",
                "-f",
                &n,
                "-l",
                &n,
                "-scale-to",
                &(width * 3 / 2).min(2400).to_string(),
                &path,
                "-",
            ])
            .kill_on_drop(true)
            .output()
            .await
            .context("pdftocairo")?;
        if !result.status.success() || result.stdout.is_empty() {
            return Err(missing());
        }
        if correction == (0, 0.) {
            result.stdout
        } else {
            tokio::task::spawn_blocking(move || {
                preview_jpeg(
                    image::load_from_memory(&result.stdout)?.into_rgb8(),
                    correction,
                )
            })
            .await
            .context("rotate PDF preview")??
        }
    } else if page == 1 && matches!(mime.as_str(), "image/png" | "image/jpeg") {
        tokio::task::spawn_blocking(move || -> Result<Vec<u8>> {
            let (w, h) = if matches!(correction.0, 90 | 270) {
                (2400, width)
            } else {
                (width, 2400)
            };
            let img = image::open(path)?.thumbnail(w, h).into_rgb8();
            preview_jpeg(img, correction)
        })
        .await
        .context("render")??
    } else {
        return Err(missing());
    };
    Ok(([(header::CONTENT_TYPE, "image/jpeg")], bytes).into_response())
}
