//! PP-LCNet document orientation classification.
use anyhow::{ensure, Result};
use image::{imageops, Pixel, RgbImage};
use ort::{
    session::{RunOptions, Session},
    value::TensorRef,
};

const SIDE: usize = 224;
const MEAN: [f32; 3] = [0.485, 0.456, 0.406];
const STD: [f32; 3] = [0.229, 0.224, 0.225];

pub(super) fn classify(
    session: &mut Session,
    image: &RgbImage,
    options: &RunOptions,
) -> Result<(u16, f32)> {
    let Some(chw) = preprocess(image, None) else {
        return Ok((0, 0.0));
    };
    let scores = predict(session, &chw, options)?;
    // PaddleX applies the label as a counterclockwise correction.
    let turns = [0, 270, 180, 90];
    if let Some(i) = scores.iter().position(|&p| p >= 0.9) {
        return Ok((turns[i], scores[i]));
    }
    // The middle of a table may contain very few words. When the axis is
    // clear but the direction is ambiguous, check the likely header edges.
    // A turn still requires a crop that positively identifies its direction.
    let sideways = scores[1] + scores[3] >= 0.9;
    let candidates: &[usize] = if sideways && scores[1] >= scores[3] {
        &[1, 3]
    } else if sideways {
        &[3, 1]
    } else if scores[2] > 0.5 {
        &[2]
    } else {
        &[]
    };
    for &i in candidates {
        if let Some(heading) = preprocess(image, Some(i)) {
            let confirmation = predict(session, &heading, options)?;
            if confirmation[i] >= 0.9 {
                return Ok((turns[i], confirmation[i]));
            }
        }
    }
    Ok((0, scores[0]))
}

fn predict(session: &mut Session, chw: &[f32], options: &RunOptions) -> Result<[f32; 4]> {
    let output = session.run_with_options(
        ort::inputs![TensorRef::from_array_view(([1, 3, SIDE, SIDE], chw))?],
        options,
    )?;
    // The pinned graph already includes softmax.
    let (_, scores) = output[0].try_extract_tensor::<f32>()?;
    ensure!(
        scores.len() == 4 && scores.iter().all(|p| (0.0..=1.0).contains(p)),
        "Unexpected PP-LCNet orientation scores"
    );
    Ok(scores.try_into()?)
}

fn preprocess(image: &RgbImage, heading: Option<usize>) -> Option<Vec<f32>> {
    // Resize the shorter edge to 256 and center-crop 224. Sample only those
    // pixel centers so a very narrow scan never needs a giant resized canvas.
    let (w, h) = image.dimensions();
    let scale = 256.0 / f64::from(w.min(h));
    let axis = |size, leading, trailing| -> [f32; SIDE] {
        let resized = (f64::from(size) * scale).round_ties_even() as usize;
        let start = match heading {
            Some(i) if i == leading => 0,
            Some(i) if i == trailing => resized - SIDE,
            _ => (resized - SIDE) / 2,
        };
        std::array::from_fn(|i| ((start + i) as f32 + 0.5) / resized as f32)
    };
    let xs = axis(w, 3, 1);
    let mut chw = vec![0.0; 3 * SIDE * SIDE];
    let mut edges = 0;
    let mut above = [0; SIDE];
    for (y, v) in axis(h, 0, 2).into_iter().enumerate() {
        let mut left = 0;
        for (x, &u) in xs.iter().enumerate() {
            let rgb = imageops::sample_bilinear(image, u, v)?;
            let luma = rgb.to_luma()[0];
            if (x > 0 && luma.abs_diff(left) >= 32) || (y > 0 && luma.abs_diff(above[x]) >= 32) {
                edges += 1;
            }
            left = luma;
            above[x] = luma;
            for c in 0..3 {
                chw[(c * SIDE + y) * SIDE + x] = (f32::from(rgb[c]) / 255.0 - MEAN[c]) / STD[c];
            }
        }
    }
    // Flat backgrounds and occasional dust can get confident predictions
    // despite carrying no orientation information.
    (edges >= 128).then_some(chw)
}
