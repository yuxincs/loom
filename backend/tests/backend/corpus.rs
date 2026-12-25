//! Small fictional uploads paired with the OCR records expected by the model fixture.

use anyhow::{Context, Result};
use image::{ImageFormat, Rgb, RgbImage};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{fs, io::Cursor, path::Path};

pub const STAMP: &str = "imgs/input/000_img_in_image_box_0_0_120_80.png";
pub const PDF_STAMP: &str = "imgs/input_page_001/000_img_in_image_box_0_0_120_80.png";
const WHITE: Rgb<u8> = Rgb([255; 3]);

#[derive(Clone)]
pub struct Document {
    pub name: String,
    pub bytes: Vec<u8>,
    pub title: String,
    pub record: Value,
}

impl Document {
    pub fn key(&self) -> String {
        format!("{:x}", Sha256::digest(&self.bytes))
    }
}

fn encode(pixels: &RgbImage, format: ImageFormat) -> Result<Vec<u8>> {
    let mut output = Cursor::new(Vec::new());
    pixels.write_to(&mut output, format)?;
    Ok(output.into_inner())
}

pub fn stamp(color: [u8; 3]) -> Result<Vec<u8>> {
    let pixels = RgbImage::from_fn(120, 80, |x, y| {
        let (x, y) = (x as i32, y as i32);
        let disk = (2 * x - 83).pow(2) + (2 * y - 83).pow(2) <= 72 * 72;
        let tick = if x <= 37 {
            (5 * (x - 18)..=22 * (x - 18)).contains(&(19 * (y - 46)))
        } else {
            (33 * (67 - x)..=50 * (67 - x)).contains(&(30 * (y - 18)))
        };
        let bars = (86..=113).contains(&x) && ((27..=36).contains(&y) || (48..=57).contains(&y));
        if (disk && !tick) || bars {
            Rgb(color)
        } else {
            WHITE
        }
    });
    encode(&pixels, ImageFormat::Png)
}

// Use the same fictional scans and OCR transcripts on every run.
pub fn generate() -> Result<Vec<Document>> {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/backend/fixtures");
    let green = stamp([0, 101, 81])?;
    let purple = stamp([123, 49, 153])?;
    let mut docs = Vec::new();
    for (name, extension, title, pages, png) in [
        ("january", "png", "", 1, Some(&green)),
        ("march", "pdf", "Orchard Power March", 1, Some(&green)),
        ("bicycle", "pdf", "", 1, Some(&purple)),
        ("hotel", "jpg", "", 1, None),
        ("ledger", "pdf", "", 2, None),
    ] {
        let markdown = fs::read_to_string(dir.join(format!("{name}.md")))?;
        let figures = png
            .into_iter()
            .map(|data| json!({"page":1,"order":0,"png":data}))
            .collect::<Vec<_>>();
        let markdown = markdown.trim();
        let mut record = json!({"markdown":markdown,"pages":pages,"figures":figures});
        if name == "ledger" {
            // The scan has 36 rows per page. Keep the continuous Markdown
            // table so the existing oversized-table chunk test still runs.
            let (first, _) = markdown
                .split_once("\n| 037 |")
                .context("ledger page break")?;
            let split = first.chars().count();
            record["page_ranges"] = json!([
                {"page":1, "start":0, "end":split},
                {"page":2, "start":split + 1, "end":markdown.chars().count()}
            ]);
        }
        docs.push(Document {
            name: name.into(),
            bytes: fs::read(dir.join(format!("{name}.{extension}")))?,
            title: title.into(),
            record,
        });
    }
    Ok(docs)
}
