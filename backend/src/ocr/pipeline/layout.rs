//! Local PP-DocLayoutV4 detection. Compute reading order from the query
//! graph before suppressing duplicate detections, as in PaddleX.
mod order;

use super::{Kind, Region};
use anyhow::{ensure, Result};
#[cfg(not(feature = "test-fixtures"))]
use image::{imageops, RgbImage};
#[cfg(not(feature = "test-fixtures"))]
use ort::{
    session::{RunOptions, Session},
    value::Tensor,
};

#[cfg(feature = "test-fixtures")]
pub(super) fn fixture(data: serde_json::Value) -> Result<Vec<Region>> {
    #[derive(serde::Deserialize)]
    struct Layout {
        regions: Vec<Region>,
        order: Option<serde_json::Value>,
    }
    let Layout { regions, order } = serde_json::from_value(data)?;
    let Some(order) = order else {
        return Ok(regions);
    };
    let indices = order::fixture(order)?;
    ensure!(indices.len() == regions.len());
    Ok(indices.into_iter().map(|i| regions[i]).collect())
}

#[cfg(not(feature = "test-fixtures"))]
pub(super) fn detect(
    detector: &mut Session,
    image: &RgbImage,
    options: &RunOptions,
) -> Result<Vec<Region>> {
    let (w, h) = image.dimensions();
    // CatmullRom allocates an intermediate buffer of width × 800 × 16
    // bytes. Bound it on exceptionally wide pages without changing crops.
    let small = if w > 8192 {
        imageops::thumbnail(image, 800, 800)
    } else {
        imageops::resize(image, 800, 800, imageops::FilterType::CatmullRom)
    };
    let mut chw = Vec::with_capacity(3 * 800 * 800);
    for c in 0..3 {
        chw.extend(small.pixels().map(|p| p[c] as f32 / 255.0));
    }
    let output = detector.run_with_options(
        ort::inputs![
            "im_shape" => Tensor::from_array(([1, 2], vec![800f32, 800.0]))?,
            "image" => Tensor::from_array(([1, 3, 800, 800], chw))?,
            "scale_factor" => Tensor::from_array(([1, 2], vec![800.0 / h as f32, 800.0 / w as f32]))?,
        ],
        options,
    )?;
    ensure!(output.len() >= 5, "Missing PP-DocLayoutV4 outputs");
    let (shape, boxes) = output[0].try_extract_tensor::<f32>()?;
    let (_, count) = output[1].try_extract_tensor::<i32>()?;
    let (id_shape, ids) = output[2].try_extract_tensor::<i64>()?;
    let (relative_shape, relative) = output[3].try_extract_tensor::<f32>()?;
    let (successor_shape, successor) = output[4].try_extract_tensor::<f32>()?;
    let (rows, trailing) = boxes.as_chunks::<10>();
    ensure!(
        trailing.is_empty()
            && **shape == [rows.len() as i64, 10]
            && count == [rows.len() as i32]
            && **id_shape == [1, 300]
            && rows.len() <= ids.len()
            && **relative_shape == [1, 300, 300]
            && **successor_shape == [1, 300, 300],
        "Unexpected PP-DocLayoutV4 output shapes"
    );
    let mut candidates = Vec::new();
    let mut queries = Vec::new();
    for (&row, &query) in rows.iter().zip(ids) {
        let [label, score, x0, y0, x1, y1, x2, y2, x3, y3] = row;
        ensure!(
            row.iter().all(|n| n.is_finite()),
            "Invalid layout prediction"
        );
        if score <= 0.3 || label < 0.0 {
            continue;
        }
        // The model supplies four corners in original page pixels. Preserve
        // their enclosing rectangle on the corrected page for archival crops.
        let xs = [x0, x1, x2, x3].map(|x| (x.round_ties_even() as u32).min(w));
        let ys = [y0, y1, y2, y3].map(|y| (y.round_ties_even() as u32).min(h));
        let bbox = [
            *xs.iter().min().unwrap(),
            *ys.iter().min().unwrap(),
            *xs.iter().max().unwrap(),
            *ys.iter().max().unwrap(),
        ];
        if bbox[0] >= bbox[2] || bbox[1] >= bbox[3] {
            continue;
        }
        let label = label as u8;
        let kind = match label {
            2 | 8..=13 | 16 => Kind::Ignore, // margins, footnotes, page and formula numbers
            3 => Kind::Chart,
            5 => Kind::Formula,
            6 => Kind::Heading,
            7 => Kind::Caption,
            14 => Kind::Figure,
            15 => Kind::InlineFormula,
            17 => Kind::Paragraph,
            20 => Kind::Seal,
            21 => Kind::Table,
            _ => Kind::Text,
        };
        candidates.push((label, score, Region { kind, bbox }));
        queries.push(query);
    }
    let order = order::reading_order(&queries, relative, successor)?;
    let mut by_score: Vec<_> = (0..candidates.len()).collect();
    by_score.sort_by(|&i, &j| candidates[j].1.total_cmp(&candidates[i].1));
    let mut keep: Vec<usize> = Vec::new();
    for i in by_score {
        let (label, _, region) = candidates[i];
        if !keep.iter().any(|&j| {
            let (other_label, _, other) = candidates[j];
            let cutoff = if label == other_label { 0.6 } else { 0.98 };
            iou(region.bbox, other.bbox) > cutoff
        }) {
            keep.push(i);
        }
    }
    Ok(order
        .into_iter()
        .filter(|i| keep.contains(i))
        .map(|i| candidates[i].2)
        .collect())
}

// The detector can label both a paragraph and its individual lines. IoU
// suppression alone won't catch this because each line is much smaller.
// Follow PaddleX's overlap policy on our rectangular crops: preserve the
// larger block but keep embedded pictures, seals and charts distinct.
pub(super) fn filter_overlaps(regions: &mut Vec<Region>, w: u32, h: u32) {
    let max_area = (w * h) as f32 * if w > h { 0.82 } else { 0.93 };
    let usable = |r: &Region| r.kind != Kind::Figure || area(r.bbox) <= max_area;
    if regions.iter().any(|r| r.kind != Kind::Ignore && usable(r)) {
        regions.retain(usable);
    }
    let visual = |k| matches!(k, Kind::Figure | Kind::Seal | Kind::Chart);
    let mut keep = vec![true; regions.len()];
    for (i, a) in regions.iter().enumerate() {
        if a.kind == Kind::Ignore {
            continue;
        }
        for (j, b) in regions.iter().enumerate().skip(i + 1) {
            if !keep[i] {
                break;
            }
            if !keep[j] || b.kind == Kind::Ignore {
                continue;
            }
            let (first, second) = (area(a.bbox), area(b.bbox));
            let overlap = intersection(a.bbox, b.bbox) / first.min(second);
            if overlap > 0.5 && [a.kind, b.kind].contains(&Kind::InlineFormula) {
                keep[i] = a.kind != Kind::InlineFormula;
                keep[j] = b.kind != Kind::InlineFormula;
            } else if overlap > 0.7 && (a.kind == b.kind || !(visual(a.kind) || visual(b.kind))) {
                keep[if first >= second { j } else { i }] = false;
            }
        }
    }
    let mut index = 0;
    regions.retain(|_| {
        index += 1;
        keep[index - 1]
    });
}

fn area([x, y, r, b]: [u32; 4]) -> f32 {
    (r.saturating_sub(x) * b.saturating_sub(y)) as f32
}

fn intersection(a: [u32; 4], b: [u32; 4]) -> f32 {
    area([
        a[0].max(b[0]),
        a[1].max(b[1]),
        a[2].min(b[2]),
        a[3].min(b[3]),
    ])
}

#[cfg(not(feature = "test-fixtures"))]
fn iou(a: [u32; 4], b: [u32; 4]) -> f32 {
    let overlap = intersection(a, b);
    overlap / (area(a) + area(b) - overlap)
}
