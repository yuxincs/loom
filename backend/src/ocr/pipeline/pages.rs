//! Decode one page at a time, checking the entire document's dimensions
//! before spending any time on inference.
use anyhow::Result;
use axum::body::Bytes;
use hayro::{
    hayro_interpret::{InterpreterSettings, InterpreterWarning},
    hayro_syntax::Pdf,
    vello_cpu::color::palette::css::WHITE,
    PixmapSettings, RenderCache,
};
use image::{
    codecs::{jpeg::JpegDecoder, png::PngDecoder},
    DynamicImage, ImageDecoder, Limits, RgbImage,
};
use std::{
    io::Cursor,
    panic::{catch_unwind, AssertUnwindSafe},
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
};

const PIXELS: u64 = 40_000_000;
const SCALE: f32 = 2.0; // PDF points to pixels at 144 dpi.

fn invalid() -> anyhow::Error {
    crate::ocr::Rejected.into()
}

// Keep malformed-file panics inside the decoder boundary. All decoder
// state belongs to this request and is discarded if unwinding occurs.
fn decode_file<T>(f: impl FnOnce() -> Result<T>) -> Result<T> {
    catch_unwind(AssertUnwindSafe(f)).map_err(|_| invalid())?
}

pub(super) fn read(
    bytes: Bytes,
    pdf: bool,
    mut process: impl FnMut(usize, RgbImage) -> Result<()>,
) -> Result<()> {
    if !pdf {
        return process(1, decode_file(|| image(&bytes))?);
    }
    let pdf = decode_file(|| document(bytes))?;
    let settings = PixmapSettings {
        x_scale: SCALE,
        y_scale: SCALE,
        bg_color: WHITE,
    };
    // A scan can be a single embedded image. Fail the request if the
    // renderer dropped an image instead of publishing an incomplete page.
    let failed = Arc::new(AtomicBool::new(false));
    let flag = failed.clone();
    let interpreter = InterpreterSettings {
        warning_sink: Arc::new(move |warning| {
            if matches!(warning, InterpreterWarning::ImageDecodeFailure) {
                flag.store(true, Ordering::Relaxed);
            }
        }),
        ..Default::default()
    };
    for (i, page) in pdf.pages().iter().enumerate() {
        let rgb = decode_file(|| {
            // Drop cached PDF images and the RGBA canvas before recognition.
            let pixmap = hayro::render(
                page,
                &RenderCache::new(),
                &interpreter,
                &Default::default(),
                &settings,
            );
            if failed.load(Ordering::Relaxed) {
                return Err(invalid());
            }
            let pixels = pixmap.data_as_u8_slice();
            let mut rgb = Vec::with_capacity(pixels.len() / 4 * 3);
            for rgba in pixels.as_chunks::<4>().0 {
                rgb.extend_from_slice(&rgba[..3]);
            }
            RgbImage::from_raw(pixmap.width().into(), pixmap.height().into(), rgb)
                .ok_or_else(invalid)
        })?;
        process(i + 1, rgb)?;
    }
    Ok(())
}

fn document(bytes: Bytes) -> Result<Pdf> {
    let pdf = Pdf::new(Arc::new(bytes)).map_err(|_| invalid())?;
    if !(1..=100).contains(&pdf.pages().len()) {
        return Err(invalid());
    }
    for page in pdf.pages().iter() {
        let (w, h) = page.render_dimensions();
        let (w, h) = (w * SCALE, h * SCALE);
        // Hayro uses u16 canvas dimensions. Check before casting to avoid
        // silently clipping an oversized page, including NaN or infinity.
        if !(1.0..=u16::MAX as f32).contains(&w)
            || !(1.0..=u16::MAX as f32).contains(&h)
            || w as u64 * h as u64 > PIXELS
        {
            return Err(invalid());
        }
    }
    Ok(pdf)
}

fn image(bytes: &[u8]) -> Result<RgbImage> {
    let input = Cursor::new(bytes);
    if bytes.starts_with(b"\x89PNG") {
        let mut limits = Limits::default();
        // Figure geometry uses a maximum canvas edge of 100,000.
        limits.max_image_width = Some(100_000);
        limits.max_image_height = Some(100_000);
        let decoder = PngDecoder::with_limits(input, limits).map_err(|_| invalid())?;
        if decoder.is_apng().map_err(|_| invalid())? {
            return Err(invalid());
        }
        decode(decoder)
    } else {
        decode(JpegDecoder::new(input).map_err(|_| invalid())?)
    }
}

fn decode(decoder: impl ImageDecoder) -> Result<RgbImage> {
    let (w, h) = decoder.dimensions();
    if !(1..=PIXELS).contains(&(u64::from(w) * u64::from(h))) {
        return Err(invalid());
    }
    let image = DynamicImage::from_decoder(decoder).map_err(|_| invalid())?;
    Ok(crate::media::on_white(image))
}
