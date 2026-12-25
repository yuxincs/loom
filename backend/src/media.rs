//! Document formats shared by upload, OCR and file rendering.
use anyhow::{Context, Result};
use image::{DynamicImage, Rgb, RgbImage};
use std::path::Path;

pub(super) const PNG: &[u8] = b"\x89PNG\r\n\x1a\n";

pub(super) fn scan_mime(data: &[u8]) -> Option<&'static str> {
    if data.starts_with(b"%PDF-") {
        Some("application/pdf")
    } else if data.starts_with(PNG) {
        Some("image/png")
    } else if data.starts_with(b"\xff\xd8\xff") {
        Some("image/jpeg")
    } else {
        None
    }
}

pub(super) fn parse_page_count(info: &[u8]) -> Option<u32> {
    String::from_utf8_lossy(info)
        .lines()
        .rev()
        .find_map(|line| line.strip_prefix("Pages:")?.trim().parse().ok())
        .filter(|&count| count > 0)
}

pub(super) async fn pdf_page_count(path: &Path) -> Result<Option<u32>> {
    let out = tokio::process::Command::new("pdfinfo")
        .env("LC_ALL", "C")
        .arg(path)
        .kill_on_drop(true)
        .output()
        .await
        .context("pdfinfo")?;
    if !out.status.success() {
        return Ok(None);
    }
    Ok(parse_page_count(&out.stdout))
}

// Composite transparent pixels over paper white so black text remains visible.
pub(super) fn on_white(image: DynamicImage) -> RgbImage {
    if !image.color().has_alpha() {
        return image.into_rgb8();
    }
    let rgba = image.into_rgba8();
    RgbImage::from_fn(rgba.width(), rgba.height(), |x, y| {
        let [r, g, b, a] = rgba.get_pixel(x, y).0;
        Rgb([r, g, b].map(|c| 255 - ((255 - u16::from(c)) * u16::from(a) / 255) as u8))
    })
}
