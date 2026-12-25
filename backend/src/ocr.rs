//! Keep PDF content, corrections, page offsets and figure ownership together.
//! Only a cropped region crosses the provider boundary in the default pipeline.
mod corrections;
mod extraction;
#[cfg(feature = "test-fixtures")]
pub(crate) mod fixtures;
mod legacy;
mod pages;
mod pipeline;

pub(crate) use corrections::PageCorrections;
pub(crate) use pages::PageRanges;
#[cfg(not(feature = "test-fixtures"))]
pub(crate) use pipeline::Pipeline;

use crate::{
    images::{self, store::Batch},
    App,
};
use anyhow::{Context, Result};
use corrections::PageCorrection;
use extraction::Extraction;
use serde::Deserialize;
use std::collections::BTreeMap;

/// Deterministic decode rejection. A bulk refresh can split the PDF or
/// rasterize a single page instead of repeating this exact input.
#[derive(Debug)]
pub(crate) struct Rejected;
impl std::fmt::Display for Rejected {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Unreadable scan or exceeds page or pixel limits")
    }
}
impl std::error::Error for Rejected {}

pub(crate) struct Checkpoint {
    pub(crate) result: Ocr,
    pub(crate) crops: Vec<images::Crop>,
    pub(crate) batch: Option<Batch>,
}

#[derive(Deserialize)]
pub(crate) struct Ocr {
    pub(crate) markdown: String,
    #[serde(default)]
    pub(crate) page_ranges: PageRanges,
    #[serde(default)]
    pub(crate) page_corrections: PageCorrections,
    pub(crate) title: Option<String>,
    pub(crate) metadata_ms: Option<f64>,
    #[serde(default)]
    images: BTreeMap<String, serde_json::Value>,
}

pub(crate) async fn recognize(
    app: &App,
    client: &crate::inference::Client,
    data: Vec<u8>,
    pages: u32,
) -> Result<Checkpoint> {
    if let Some(request) = client.legacy_ocr()? {
        let mut output = legacy::recognize(app, request, data, pages).await?;
        // Legacy OCR always returns a title. A separate metadata provider
        // owns this stage when an installation migrates one role at a time.
        if !client.legacy_metadata() {
            output.result.title = None;
            output.result.metadata_ms = None;
        }
        return Ok(output);
    }

    let mime = crate::media::scan_mime(&data).context("Expected a PDF, PNG or JPEG")?;
    let pdf = mime == "application/pdf";
    #[cfg(feature = "test-fixtures")]
    let task = fixtures::recognize(client, data, pdf);
    #[cfg(not(feature = "test-fixtures"))]
    let task = app.ocr.recognize(client, data, pdf);
    let output = tokio::time::timeout(std::time::Duration::from_secs(1800), task).await??;
    let dir = app.dir.clone();
    app.db(move |c| output.checkpoint(c, &dir, pages)).await
}
