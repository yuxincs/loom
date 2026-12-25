//! Debug-only layout and OCR records for the disposable serial HTTP suite.
use super::{pages::PageRange, pipeline, Extraction, PageCorrection};
use crate::inference::Client;
use anyhow::{ensure, Context, Result};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    env,
    path::{Path, PathBuf},
};

#[derive(Deserialize)]
struct Figure {
    page: u32,
    order: usize,
    png: Vec<u8>,
}

#[derive(Deserialize)]
struct Record {
    pages: usize,
    markdown: String,
    recognition: Option<serde_json::Value>,
    page_ranges: Option<Vec<PageRange>>,
    #[serde(default)]
    page_corrections: Vec<PageCorrection>,
    #[serde(default)]
    figures: Vec<Figure>,
    #[serde(default)]
    block: bool,
}

fn root() -> Result<PathBuf> {
    Ok(
        PathBuf::from(env::var_os("LOOM_FIXTURE_DIR").context("Missing fixture library")?)
            .canonicalize()?,
    )
}

pub(crate) fn validate(library: &Path) -> Result<()> {
    let dir = root()?;
    ensure!(
        dir.join(".test-only").is_file()
            && library.starts_with(&dir)
            && (env::var_os("LOOM_INFERENCE_URL").is_some()
                || env::var_os("LOOM_AI_URL").is_some()),
        "Fixtures require the isolated backend test harness"
    );
    if let Ok(addr) = env::var("LOOM_HTTPS_BIND") {
        ensure!(
            addr.parse::<std::net::SocketAddr>()?.ip().is_loopback(),
            "Test TLS must be loopback"
        );
    }
    Ok(())
}

pub(super) async fn recognize(client: &Client, bytes: Vec<u8>, pdf: bool) -> Result<Extraction> {
    let mut records: BTreeMap<String, Record> =
        serde_json::from_slice(&tokio::fs::read(root()?.join("fixtures.json")).await?)?;
    let hash = hex::encode(Sha256::digest(&bytes));
    let record = records
        .remove(&hash)
        .or_else(|| {
            // Split PDFs get new file identifiers on each invocation.
            if !pdf {
                return None;
            }
            let count = String::from_utf8_lossy(&bytes)
                .split("/Type")
                .skip(1)
                .map(str::trim_start)
                .filter(|s| s.starts_with("/Page") && !s.starts_with("/Pages"))
                .count();
            records.remove(&format!("pdf:{count}"))
        })
        .ok_or(super::Rejected)?;
    ensure!((1..=100).contains(&record.pages), super::Rejected);
    if let Some(layout) = record.recognition {
        ensure!(!pdf && record.pages == 1);
        return pipeline::fixture(client, bytes, layout).await;
    }
    let mut output = Extraction::new(pdf);
    output.page_corrections = record.page_corrections;
    output.push_page(&record.markdown);
    if let Some(ranges) = record.page_ranges {
        output.page_ranges = ranges;
    } else {
        for _ in 1..record.pages {
            output.push_page("");
        }
    }
    for figure in record.figures {
        output.figure(
            figure.page,
            figure.order,
            [0, 0, 120, 80],
            [1200, 1600],
            figure.png,
        )?;
    }
    if record.block {
        client.pause().await?;
    }
    Ok(output)
}
