//! Render a corrected copy into a file reserved by the storage transaction.
//! Only image originals are decoded to pixels. PDF content stays searchable.
use crate::{ocr::PageCorrections, scan};
use anyhow::{bail, ensure, Context, Result};
use image::{
    codecs::jpeg::JpegEncoder, DynamicImage, ImageDecoder, ImageFormat, ImageReader, RgbImage,
};
use lopdf::{Dictionary, Document, Object, ObjectId, Stream};
use rustix::fs::{open, Mode, OFlags};
use std::{
    collections::HashSet,
    fs::File,
    io::{BufWriter, Read, Write},
    os::unix::fs::PermissionsExt,
    path::Path,
    process::{Command, Stdio},
};

pub(super) fn write(
    source: &Path,
    destination: &Path,
    mime: &str,
    corrections: &str,
) -> Result<()> {
    let file = File::from(open(
        destination,
        OFlags::WRONLY | OFlags::NOFOLLOW | OFlags::CLOEXEC | OFlags::NONBLOCK,
        Mode::empty(),
    )?);
    let meta = file.metadata()?;
    ensure!(
        meta.is_file() && meta.len() == 0,
        "Expected a reserved empty file"
    );
    let mut writer = BufWriter::new(file);
    let mut magic = [0; 12];
    File::open(source)?.read_exact(&mut magic)?;
    if magic.starts_with(b"%PDF-") {
        let mut pdf = Document::load(source)?;
        let pages = pdf.get_pages();
        ensure!(!pages.is_empty(), "No readable PDF pages");
        let corrections = PageCorrections::restore(Some(corrections), pages.len().try_into()?)?;
        for (page, id) in pages {
            let (angle, tilt) = corrections.at(page);
            // A page's inherited /Rotate applies to content and annotations
            // together, including pages whose crop has a nonzero origin.
            if angle != 0 {
                let base = inherited(&pdf, id, b"Rotate")?
                    .map(Object::as_i64)
                    .transpose()?
                    .unwrap_or(0);
                let angle = (base.rem_euclid(360) + i64::from(angle)) % 360;
                pdf.get_dictionary_mut(id)?.set("Rotate", angle);
            }
            if tilt != 0.0 {
                deskew(&mut pdf, id, tilt)?;
            }
        }
        pdf.save_to(&mut writer)?;
    } else {
        let (angle, tilt) = PageCorrections::restore(Some(corrections), 1)?.at(1);
        let heic = &magic[4..8] == b"ftyp";
        let image = if heic {
            decode_heic(source, tilt)?
        } else {
            decode(source, tilt)?
        };
        let image = scan::rotate(image, angle, tilt);
        if !heic && mime == "image/jpeg" {
            JpegEncoder::new_with_quality(&mut writer, 95).encode_image(&image)?;
        } else {
            image.write_to(&mut writer, ImageFormat::Png)?;
        }
    }
    writer.flush()?;
    Ok(())
}

fn decode_heic(source: &Path, tilt: f32) -> Result<RgbImage> {
    let temp = tempfile::Builder::new()
        .prefix("loom-render-")
        .permissions(std::fs::Permissions::from_mode(0o700))
        .tempdir()?;
    let png = temp.path().join("decoded.png");
    let status = Command::new("/usr/bin/sips")
        .args(["-s", "format", "png"])
        .arg(std::path::absolute(source)?)
        .arg("--out")
        .arg(&png)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()?;
    ensure!(status.success(), "Could not decode HEIC");
    decode(&png, tilt)
}

fn decode(source: &Path, tilt: f32) -> Result<RgbImage> {
    let decoder = ImageReader::open(source)?
        .with_guessed_format()?
        .into_decoder()?;
    let (w, h) = decoder.dimensions();
    ensure!((1..=40_000_000).contains(&(u64::from(w) * u64::from(h))));
    // Narrow images can grow substantially after even a small tilt.
    let (s, c) = tilt.abs().to_radians().sin_cos();
    let (w, h) = (w as f32, h as f32);
    ensure!((w * c + h * s).ceil() * (h * c + w * s).ceil() <= 80_000_000.);
    Ok(crate::media::on_white(DynamicImage::from_decoder(decoder)?))
}

fn inherited<'a>(pdf: &'a Document, mut id: ObjectId, key: &[u8]) -> Result<Option<&'a Object>> {
    let mut seen = HashSet::new();
    while seen.insert(id) {
        let node = pdf.get_dictionary(id)?;
        if node.has(key) {
            let value = node.get_deref(key, pdf)?;
            if !value.is_null() {
                return Ok(Some(value));
            }
        }
        let Ok(parent) = node.get(b"Parent") else {
            return Ok(None);
        };
        id = parent.as_reference()?;
    }
    bail!("Cyclic PDF page tree")
}

type Rect = [f64; 4];

fn rect(value: &Object) -> Result<Rect> {
    let [a, b, c, d] = value.as_array()?.as_slice() else {
        bail!("Invalid PDF rectangle")
    };
    let (x, y) = (a.as_float_f64()?, b.as_float_f64()?);
    let (u, v) = (c.as_float_f64()?, d.as_float_f64()?);
    Ok([x.min(u), y.min(v), x.max(u), y.max(v)])
}

struct Rotation {
    cos: f64,
    sin: f64,
    dx: f64,
    dy: f64,
}

impl Rotation {
    fn new([x, y, u, v]: Rect, tilt: f32) -> Self {
        // Default PDF coordinates point up. Positive OCR angles turn clockwise.
        let (sin, cos) = (-f64::from(tilt)).to_radians().sin_cos();
        let (cx, cy) = ((x + u) / 2., (y + v) / 2.);
        Self {
            cos,
            sin,
            dx: cx - cos * cx + sin * cy,
            dy: cy - sin * cx - cos * cy,
        }
    }

    fn point(&self, x: f64, y: f64) -> [f64; 2] {
        [
            self.cos * x - self.sin * y + self.dx,
            self.sin * x + self.cos * y + self.dy,
        ]
    }

    fn bounds(&self, [x, y, u, v]: Rect) -> Vec<Object> {
        let [cx, cy] = self.point((x + u) / 2., (y + v) / 2.);
        let (w, h) = ((u - x) / 2., (v - y) / 2.);
        let (s, c) = (self.sin.abs(), self.cos.abs());
        let (rx, ry) = (w * c + h * s, w * s + h * c);
        [cx - rx, cy - ry, cx + rx, cy + ry]
            .map(Object::Real)
            .into()
    }

    fn annotation(&self, note: &mut Dictionary) {
        if let Some(r) = note.get(b"Rect").ok().and_then(|r| rect(r).ok()) {
            note.set("Rect", self.bounds(r));
        }
        for key in ["QuadPoints", "Vertices", "L", "CL"] {
            if let Ok(points) = note.get_mut(key.as_bytes()).and_then(Object::as_array_mut) {
                self.points(points);
            }
        }
        if let Ok(lines) = note.get_mut(b"InkList").and_then(Object::as_array_mut) {
            for line in lines.iter_mut().filter_map(|line| line.as_array_mut().ok()) {
                self.points(line);
            }
        }
    }

    fn points(&self, points: &mut [Object]) {
        for [x, y] in points.as_chunks_mut::<2>().0 {
            if let (Ok(a), Ok(b)) = (x.as_float_f64(), y.as_float_f64()) {
                [*x, *y] = self.point(a, b).map(Object::Real);
            }
        }
    }
}

fn deskew(pdf: &mut Document, id: ObjectId, tilt: f32) -> Result<()> {
    let media = rect(inherited(pdf, id, b"MediaBox")?.context("Missing PDF media box")?)?;
    let crop = inherited(pdf, id, b"CropBox")?
        .map(rect)
        .transpose()?
        .unwrap_or(media);
    let [x, y, u, v] = [
        crop[0].max(media[0]),
        crop[1].max(media[1]),
        crop[2].min(media[2]),
        crop[3].min(media[3]),
    ];
    ensure!(x < u && y < v, "Empty PDF crop box");
    let rotation = Rotation::new([x, y, u, v], tilt);
    let Rotation { cos, sin, dx, dy } = rotation;
    // Prepend the affine transform and clip to the original visible sheet.
    // Expanding its axis-aligned bounds must not expose cropped-out marks.
    // Reuse every original stream, including shared and compressed streams.
    let prefix = format!(
        "q\n{cos} {sin} {} {cos} {dx} {dy} cm\n{x} {y} {} {} re W n\n",
        -sin,
        u - x,
        v - y
    );
    let mut contents = Vec::new();
    if let Ok(entry) = pdf.get_dictionary(id)?.get(b"Contents") {
        match pdf.dereference(entry)?.1 {
            Object::Stream(_) => contents.push(entry.clone()),
            Object::Array(parts) => contents.extend_from_slice(parts),
            Object::Null => {}
            _ => bail!("Invalid PDF page contents"),
        }
        // A dangling reference would otherwise produce an apparently valid
        // corrected copy with part (or all) of a page missing.
        for part in &contents {
            pdf.get_object(part.as_reference()?)?.as_stream()?;
        }
    }
    let start = pdf.add_object(Stream::new(Dictionary::new(), prefix.into_bytes()));
    contents.insert(0, Object::Reference(start));
    contents.push(Object::Reference(
        pdf.add_object(Stream::new(Dictionary::new(), b"\nQ\n".to_vec())),
    ));
    let page = pdf.get_dictionary_mut(id)?;
    page.set("Contents", contents);
    page.set("MediaBox", rotation.bounds(media));
    page.set("CropBox", rotation.bounds([x, y, u, v]));
    for key in ["ArtBox", "BleedBox", "TrimBox"] {
        if let Some(bounds) = page.get(key.as_bytes()).ok().and_then(|r| rect(r).ok()) {
            page.set(key, rotation.bounds(bounds));
        }
    }
    if page.has(b"Annots") {
        for annotation in pdf.get_page_annotations_mut(id)? {
            rotation.annotation(annotation);
        }
    }
    Ok(())
}
