//! Receive the previous Loom AI document protocol only when explicitly configured.
use super::{Checkpoint, Ocr};
use crate::{
    images::{
        self,
        store::{valid_hash, Batch},
    },
    inference::{self, ProviderError},
    App,
};
use anyhow::{ensure, Context, Result};
use axum::{body::Bytes, http::header};
use multer::Multipart;
use std::collections::BTreeMap;

pub(super) async fn recognize(
    app: &App,
    request: reqwest::RequestBuilder,
    data: Vec<u8>,
    pages: u32,
) -> Result<Checkpoint> {
    let (name, mime) = if data.starts_with(b"%PDF-") {
        ("scan.pdf", "application/pdf")
    } else if data.starts_with(b"\x89PNG") {
        ("scan.png", "image/png")
    } else {
        ("scan.jpg", "image/jpeg")
    };
    let file = reqwest::multipart::Part::bytes(data)
        .file_name(name)
        .mime_str(mime)?;
    let request = request
        .header(header::ACCEPT, "multipart/mixed")
        .multipart(reqwest::multipart::Form::new().part("file", file));
    let response = inference::send(request).await?;
    match receive(app, response, pages).await {
        // Multipart failures can include remote field names, headers or a
        // nested transport error. Discard that chain before reporting a retry.
        Err(error) if error.is::<multer::Error>() => Err(ProviderError::Decode.into()),
        result => result,
    }
}

// Bound each part by its own declared size, without preallocating an
// untrusted length. No image count or whole-document payload limit.
async fn part(parts: &mut Multipart<'_>, expected: Option<(&str, u64)>) -> Result<Bytes> {
    let mut field = parts.next_field().await?.context("Missing OCR part")?;
    let headers = field.headers();
    ensure!(
        headers.get_all(header::CONTENT_TYPE).iter().count() == 1
            && headers.get_all(header::CONTENT_LENGTH).iter().count() == 1
    );
    let length: u64 = headers[header::CONTENT_LENGTH].to_str()?.parse()?;
    ensure!(length > 0);
    if let Some((hash, size)) = expected {
        ensure!(
            headers[header::CONTENT_TYPE] == "image/png"
                && length == size
                && headers.get_all("content-id").iter().count() == 1
                && headers["content-id"] == format!("<{hash}>"),
            "Unexpected OCR image part"
        );
    } else {
        ensure!(
            headers[header::CONTENT_TYPE] == "application/json"
                && !headers.contains_key("content-id"),
            "Invalid OCR manifest headers"
        );
    }
    let mut data = Vec::new();
    while let Some(chunk) = field.chunk().await? {
        ensure!(
            chunk.len() as u64 <= length - data.len() as u64,
            "Long OCR part"
        );
        data.extend_from_slice(&chunk);
    }
    ensure!(data.len() as u64 == length, "Short OCR part");
    Ok(data.into())
}

async fn receive(app: &App, response: reqwest::Response, pages: u32) -> Result<Checkpoint> {
    let mime = response
        .headers()
        .get(header::CONTENT_TYPE)
        .context("Missing OCR response type")?
        .to_str()?
        .parse::<mime::Mime>()?;
    let (mut result, parts): (Ocr, _) = match mime.essence_str() {
        "multipart/mixed" => {
            let boundary = mime
                .get_param(mime::BOUNDARY)
                .context("Missing OCR boundary")?
                .as_str();
            ensure!(!boundary.is_empty() && boundary.len() <= 70);
            let mut parts = Multipart::new(response.bytes_stream(), boundary);
            let result = serde_json::from_slice(&part(&mut parts, None).await?)?;
            (result, Some(parts))
        }
        "application/json" => {
            let bytes = response.bytes().await.map_err(ProviderError::from)?;
            (serde_json::from_slice(&bytes)?, None)
        }
        _ => anyhow::bail!("Unexpected OCR response type"),
    };
    let title = result
        .title
        .as_deref()
        .context("Missing OCR title")?
        .trim()
        .to_owned();
    ensure!(
        !result.markdown.trim().is_empty()
            && !title.is_empty()
            && title.chars().count() <= 240
            && result
                .metadata_ms
                .is_none_or(|ms| ms.is_finite() && ms >= 0.0),
        "Invalid recognition response"
    );
    result.title = Some(title);
    result.page_ranges.validate(&result.markdown, pages)?;
    result.page_corrections.validate(pages)?;
    let mut sizes = BTreeMap::new();
    let mut hashes = BTreeMap::new();
    if parts.is_some() {
        for (src, image) in &result.images {
            let hash = image["sha256"]
                .as_str()
                .filter(|h| valid_hash(h))
                .context("Invalid image hash")?;
            let size = image["bytes"]
                .as_u64()
                .filter(|n| *n > 0)
                .context("Invalid image length")?;
            ensure!(sizes
                .insert(hash.to_owned(), size)
                .is_none_or(|n| n == size));
            ensure!(image["page"]
                .as_u64()
                .is_some_and(|page| page <= u64::from(pages)));
            hashes.insert(src.clone(), hash.to_owned());
        }
    }
    let mut crops = images::parse(&result.markdown, std::mem::take(&mut result.images));
    let mut batch = None;
    if let Some(mut parts) = parts {
        ensure!(crops.len() == hashes.len(), "Invalid OCR image reference");
        if !sizes.is_empty() {
            let root = app.dir.clone();
            let keys = sizes.keys().cloned().collect();
            let mut files = app.db(move |c| Batch::reserve(c, &root, keys)).await?;
            for (hash, size) in sizes {
                let png = part(&mut parts, Some((&hash, size))).await?;
                files = app
                    .db(move |c| {
                        files.put(c, &hash, &png)?;
                        Ok(files)
                    })
                    .await?;
            }
            for crop in &mut crops {
                crop.sha256 = Some(hashes.remove(&crop.src).context("Unverified OCR image")?);
            }
            batch = Some(files);
        }
        ensure!(parts.next_field().await?.is_none(), "Extra OCR attachment");
    }
    Ok(Checkpoint {
        result,
        crops,
        batch,
    })
}
