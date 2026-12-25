//! Per-region prompts and recovery. A partial response never contributes
//! to the published transcript, even when other regions succeeded.
use super::{Kind, Region};
use crate::inference::{Client, ProviderError};
use anyhow::{ensure, Result};
use image::{codecs::png::PngEncoder, imageops, Rgb, RgbImage};
use std::{collections::HashMap, sync::Arc};

const TOKENS: u32 = 8192;

pub(super) enum Block {
    Text(String),
    Figure(Vec<u8>),
}

struct Crop {
    page: Arc<RgbImage>,
    bbox: [u32; 4],
}

impl Crop {
    // Keep only the shared page and coordinates while inference is in
    // progress. PNG encoding and copying pixels are CPU work.
    async fn png(&self, pad: bool) -> Result<Vec<u8>> {
        let page = self.page.clone();
        let [x, y, right, bottom] = self.bbox;
        tokio::task::spawn_blocking(move || {
            let (w, h) = (right - x, bottom - y);
            let crop = imageops::crop_imm(&*page, x, y, w, h);
            let image = if pad && (w as u64 + 32) * (h as u64 + 32) <= 40_000_000 {
                let mut canvas = RgbImage::from_pixel(w + 32, h + 32, Rgb([255; 3]));
                imageops::replace(&mut canvas, &*crop, 16, 16);
                canvas
            } else {
                crop.to_image()
            };
            let mut png = Vec::new();
            image.write_with_encoder(PngEncoder::new(&mut png))?;
            Ok(png)
        })
        .await?
    }

    // Cut only on a full-width gap close to the midpoint. Require a clear
    // row on both sides of the cut, never splitting across a character.
    fn split(&self) -> Option<[Self; 2]> {
        let [x, y, right, bottom] = self.bbox;
        let h = bottom - y;
        if h < 128 {
            return None;
        }
        let mid = y + h / 2;
        let clear =
            |row| (x..right).all(|col| self.page.get_pixel(col, row).0.iter().all(|v| *v >= 220));
        let cut = (0..=h / 6)
            .flat_map(|delta| [mid - delta, mid + delta])
            .find(|&y| (y - 1..=y + 1).all(clear))?;
        Some(
            [[x, y, right, cut], [x, cut, right, bottom]].map(|bbox| Self {
                bbox,
                page: self.page.clone(),
            }),
        )
    }

    fn blank(&self) -> bool {
        let [x, y, right, bottom] = self.bbox;
        (y..bottom).all(|row| (x..right).all(|col| self.page.get_pixel(col, row).0 == [255; 3]))
    }
}

pub(super) async fn read(
    client: &Client,
    page: Arc<RgbImage>,
    region: Region,
    fallback: bool,
) -> Result<Block> {
    let crop = Crop {
        page,
        bbox: region.bbox,
    };
    let kind = region.kind;
    let prompt = match kind {
        Kind::Figure => return Ok(Block::Figure(crop.png(false).await?)),
        Kind::Table => Some("Table Recognition:"),
        Kind::Chart => Some("Chart to Table:"),
        Kind::Formula | Kind::InlineFormula => Some("Formula Recognition:"),
        Kind::Seal => Some("Seal Recognition:"),
        _ => None,
    };
    if let Some(prompt) = prompt {
        match client
            .ocr(crop.png(false).await?, prompt, TOKENS, false)
            .await
        {
            Ok((out, false)) if !out.trim().is_empty() => {
                let raw = out.trim();
                let text = match kind {
                    Kind::Table | Kind::Chart if raw.starts_with("<otsl>") => {
                        super::otsl::table(raw)
                    }
                    Kind::Table if !raw.starts_with('|') => None,
                    Kind::Formula if !raw.starts_with("$$") => Some(format!("$$\n{raw}\n$$")),
                    Kind::InlineFormula if !raw.starts_with('$') => Some(format!("${raw}$")),
                    _ => Some(raw.to_owned()),
                };
                if let Some(text) = text {
                    return Ok(Block::Text(text));
                }
            }
            Err(error) if unavailable(&error) => return Err(error),
            _ => (),
        }
        // A malformed table or failed specialist pass gets one text pass
        // on this exact region, never a second recognition of the page.
    }
    let text = text(client, crop, fallback).await?;
    Ok(Block::Text(match kind {
        Kind::Heading if !text.starts_with('#') => format!("# {text}"),
        Kind::Paragraph if !text.starts_with('#') => format!("## {text}"),
        Kind::Caption => format!("*{text}*"),
        _ => text,
    }))
}

// The durable worker handles service outages. Retrying with smaller crops
// cannot fix a transport, authentication or configuration failure.
fn unavailable(error: &anyhow::Error) -> bool {
    matches!(
        error.downcast_ref::<ProviderError>(),
        Some(
            ProviderError::Timeout
                | ProviderError::Connect
                | ProviderError::Status(401 | 403 | 404 | 429 | 503)
        )
    )
}

async fn text(client: &Client, crop: Crop, fallback: bool) -> Result<String> {
    const PROMPT: &str = "Text Recognition:";
    let mut pending = vec![(crop, 0)];
    let mut blocks = Vec::new();
    while let Some((crop, depth)) = pending.pop() {
        if depth > 0 && crop.blank() {
            continue;
        }
        let response = client
            .ocr(crop.png(false).await?, PROMPT, TOKENS, false)
            .await;
        let failure = match response {
            Ok((output, false)) => {
                let text = output.trim();
                ensure!(
                    !text.is_empty() || (fallback && depth == 0),
                    "Empty OCR region"
                );
                blocks.push(text.to_owned());
                continue;
            }
            Err(error) if unavailable(&error) => return Err(error),
            failure => failure,
        };

        // At most four strips in reading order, each independently retried.
        if depth < 2 {
            if let Some([top, bottom]) = crop.split() {
                pending.push((bottom, depth + 1));
                pending.push((top, depth + 1));
                continue;
            }
        }

        // Thin lines may be too short for the projector. For an exhausted
        // context, allow more output tokens and penalize a known loop only.
        let [x, y, right, bottom] = crop.bbox;
        let thin = (right - x).min(bottom - y) < 128;
        let (tokens, looping) = match failure {
            Ok((partial, _)) => {
                let looping = partial.as_bytes().last_chunk::<1024>().is_some_and(|tail| {
                    (1..=256).any(|period| tail[period..] == tail[..tail.len() - period])
                });
                (TOKENS * 2, looping)
            }
            Err(_) if thin && depth < 2 => (TOKENS, false),
            Err(error) => return Err(error),
        };
        let png = crop.png(thin || looping).await?;
        let (out, truncated) = client.ocr(png, PROMPT, tokens, looping).await?;
        ensure!(!truncated && !out.trim().is_empty(), "Incomplete OCR retry");
        ensure!(
            !looping || !still_repeating(&out),
            "OCR retry still repeating"
        );
        blocks.push(out.trim().to_owned());
    }
    ensure!(!blocks.is_empty(), "Empty OCR retry");
    Ok(blocks.join("\n\n"))
}

// Only a retry of an already looping generation gets this check. Fail the
// whole attempt for a fresh raster, never deduplicate possibly genuine rows.
fn still_repeating(text: &str) -> bool {
    let mut counts = HashMap::new();
    let mut lines = 0usize;
    for line in text.lines().map(str::trim).filter(|s| !s.is_empty()) {
        lines += 1;
        if line.len() >= 24 {
            *counts.entry(line).or_insert(0usize) += 1;
        }
    }
    counts.values().any(|&n| n >= 16 && n * 3 >= lines)
}
