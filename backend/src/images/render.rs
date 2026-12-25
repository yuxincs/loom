//! Reconstruct a visible figure from its original. No AI calls, saved previews
//! or document-supplied paths are involved.
use super::Geometry;
use crate::{missing, Failure};
use anyhow::{ensure, Context, Result};
use image::{codecs::png::PngEncoder, imageops, ImageEncoder, ImageFormat, Rgb, RgbImage};
use std::{
    collections::HashMap,
    sync::{Arc, Weak},
    time::Duration,
};
use tokio::{
    io::AsyncReadExt,
    sync::{Mutex, OnceCell, OwnedSemaphorePermit},
};

const WHITE: Rgb<u8> = Rgb([255; 3]);
// Bound peak working memory, independent of the number of images in a document.
const MAX_SIDE: u32 = 6400;

type Page = OnceCell<Arc<RgbImage>>;
type InFlight = HashMap<(String, u32), Weak<Page>>;

#[derive(Clone, Default)]
pub struct Pages(Arc<Mutex<InFlight>>);

impl Pages {
    async fn shared(&self, key: (String, u32)) -> Arc<Page> {
        let mut active = self.0.lock().await;
        active.retain(|_, old| old.strong_count() > 0);
        if let Some(page) = active.get(&key).and_then(Weak::upgrade) {
            return page;
        }
        let page = Arc::new(OnceCell::new());
        active.insert(key, Arc::downgrade(&page));
        page
    }

    pub(super) async fn figure(
        &self,
        path: String,
        geometry: Geometry,
        permit: OwnedSemaphorePermit,
    ) -> Result<Vec<u8>, Failure> {
        // Only overlapping requests share pixel data. After the last one
        // completes, even a very large page is immediately reclaimable.
        let page = self.shared((path.clone(), geometry.page)).await;
        let pixels = page
            .get_or_try_init(|| load(path, &geometry))
            .await?
            .clone();
        tokio::task::spawn_blocking(move || {
            let (_permit, _page) = (permit, page);
            let crop = crop(&pixels, &geometry);
            let mut bytes = Vec::new();
            PngEncoder::new(&mut bytes)
                .write_image(
                    crop.as_raw(),
                    crop.width(),
                    crop.height(),
                    image::ExtendedColorType::Rgb8,
                )
                .context("encode figure")?;
            Ok(bytes)
        })
        .await
        .context("render figure")?
    }
}

// Use the same engine, RGB colour space, crop box and two pixels per point
// as MiniCPM. PPM avoids encoding a whole PNG just to read a small figure.
async fn pdf_page(path: &str, geometry: &Geometry) -> std::io::Result<std::process::Output> {
    let n = geometry.page.to_string();
    let side = MAX_SIDE.to_string();
    let output = tokio::process::Command::new("mutool")
        .args([
            "draw", "-q", "-F", "pnm", "-c", "rgb", "-o", "-", "-b", "CropBox", "-r", "144", "-w",
            &side, "-h", &side, path, &n,
        ])
        .kill_on_drop(true)
        .output()
        .await;
    if !matches!(&output,Err(error) if error.kind()==std::io::ErrorKind::NotFound) {
        return output;
    }
    // A machine with just the existing Poppler preview tools can still
    // render figures. Fine edges may differ slightly from the SDK.
    let mut cmd = tokio::process::Command::new("pdftoppm");
    cmd.args(["-singlefile", "-cropbox", "-f", &n, "-l", &n]);
    if geometry.page_width.max(geometry.page_height) <= MAX_SIDE {
        cmd.args(["-r", "144", "-W", &side, "-H", &side]);
    } else {
        cmd.args(["-scale-to", &side]);
    }
    cmd.arg(path).kill_on_drop(true).output().await
}

async fn load(path: String, geometry: &Geometry) -> Result<Arc<RgbImage>, Failure> {
    // Imported originals can have incorrect MIME metadata. Follow the same
    // signature check as the refresh worker instead of relying on a suffix.
    let mut signature = [0; 8];
    tokio::fs::File::open(&path)
        .await
        .map_err(|_| missing())?
        .read_exact(&mut signature)
        .await
        .map_err(|_| missing())?;
    let image = if signature.starts_with(b"%PDF-") {
        let output = tokio::time::timeout(Duration::from_secs(30), pdf_page(&path, geometry))
            .await
            .context("PDF render timeout")?
            .context("render PDF page")?;
        if !output.status.success() || output.stdout.is_empty() {
            return Err(missing());
        }
        tokio::task::spawn_blocking(move || {
            image::load_from_memory_with_format(&output.stdout, ImageFormat::Pnm)
                .map(|img| img.into_rgb8())
                .context("decode PDF page")
        })
        .await
        .context("PDF page")??
    } else if geometry.page == 1
        && (signature.starts_with(b"\x89PNG") || signature.starts_with(b"\xff\xd8\xff"))
    {
        tokio::task::spawn_blocking(move || -> Result<RgbImage> {
            let open =
                || -> Result<_> { Ok(image::ImageReader::open(&path)?.with_guessed_format()?) };
            let (w, h) = open()?.into_dimensions()?;
            ensure!(u64::from(w) * u64::from(h) <= 40_000_000, "image too large");
            Ok(open()?.decode()?.into_rgb8())
        })
        .await
        .context("source image")??
    } else {
        return Err(missing());
    };
    Ok(Arc::new(image))
}

fn crop(source: &RgbImage, g: &Geometry) -> RgbImage {
    let [left, top, right, bottom] = g.bbox;
    let (width, height) = (right - left, bottom - top);
    let scale = (MAX_SIDE as f64 / width.max(height) as f64).min(1.);
    let (w, h) = source.dimensions();
    let mut output = if g.angle == 0. && (w, h) == (g.page_width, g.page_height) && scale == 1. {
        imageops::crop_imm(source, left, top, width, height).to_image()
    } else {
        // Invert MiniCPM's rotation around the page centre, including the
        // expanded white canvas. Sample just this figure in a single pass.
        // The canvas ratios also account for PDFs sent to OCR as a PNG.
        let (sin, cos) = g.angle.to_radians().sin_cos();
        let (w, h) = (w as f64, h as f64);
        // Round away floating-point noise at exact 90-degree multiples.
        let cw = (w * cos.abs() + h * sin.abs() - 1e-8).ceil();
        let ch = (h * cos.abs() + w * sin.abs() - 1e-8).ceil();
        let out_w = (width as f64 * scale).round().max(1.) as u32;
        let out_h = (height as f64 * scale).round().max(1.) as u32;
        RgbImage::from_fn(out_w, out_h, |x, y| {
            let dx = ((left as f64 + (x as f64 + 0.5) / scale) / g.page_width as f64 - 0.5) * cw;
            let dy = ((top as f64 + (y as f64 + 0.5) / scale) / g.page_height as f64 - 0.5) * ch;
            let sx = (w - 1.) / 2.0 + cos * dx - sin * dy;
            let sy = (h - 1.) / 2.0 + sin * dx + cos * dy;
            imageops::interpolate_bilinear(source, sx as f32, sy as f32).unwrap_or(WHITE)
        })
    };
    if let Some(points) = &g.polygon {
        mask(&mut output, points, left, top, scale);
    }
    output
}

// Fill the polygon with the even-odd rule. Layout points can be just outside
// the crop or page, so clip the spans, not the polygon vertices.
fn mask(image: &mut RgbImage, points: &[[i32; 2]], left: u32, top: u32, scale: f64) {
    let (w, h) = (image.width() as i32, image.height() as i32);
    let local = points
        .iter()
        .map(|&[x, y]| {
            [
                ((x - left as i32) as f64 * scale).round() as i32,
                ((y - top as i32) as f64 * scale).round() as i32,
            ]
        })
        .collect::<Vec<_>>();
    let mut spans = vec![Vec::new(); h as usize];
    let mut inside = vec![false; w as usize * h as usize];
    for (&[x0, y0], &[x1, y1]) in local.iter().zip(local.iter().cycle().skip(1)) {
        let (dx, dy) = ((x1 - x0) as f64, (y1 - y0) as f64);
        if y0 != y1 {
            for y in y0.min(y1).max(0)..y0.max(y1).min(h) {
                spans[y as usize].push(x0 as f64 + (y - y0) as f64 * dx / dy);
            }
        }
        // Include integer boundary pixels as in the SDK's filled mask.
        let mut mark = |x: i32, y: i32| {
            if (0..w).contains(&x) && (0..h).contains(&y) {
                inside[(y * w + x) as usize] = true;
            }
        };
        if dx.abs() > dy.abs() {
            for x in x0.min(x1).max(0)..=x0.max(x1).min(w - 1) {
                mark(x, (y0 as f64 + (x - x0) as f64 * dy / dx).round() as i32);
            }
        } else if y0 != y1 {
            for y in y0.min(y1).max(0)..=y0.max(y1).min(h - 1) {
                mark((x0 as f64 + (y - y0) as f64 * dx / dy).round() as i32, y);
            }
        }
    }
    for (row, xs) in inside.chunks_exact_mut(w as usize).zip(spans.iter_mut()) {
        xs.sort_unstable_by(f64::total_cmp);
        for pair in xs.as_chunks::<2>().0 {
            let start = (pair[0].ceil() as i32).max(0);
            let end = (pair[1].floor() as i32).min(w - 1);
            if start <= end {
                row[start as usize..=end as usize].fill(true);
            }
        }
    }
    for (pixel, keep) in image.pixels_mut().zip(inside) {
        if !keep {
            *pixel = WHITE;
        }
    }
}
