//! Estimate small text-line tilt after page orientation is known. Sweeping
//! one vertical offset per column avoids rotating dozens of full-size images.
use image::{imageops, RgbImage};

// Units of 1/20 degree. Coarse samples are 0.25 degrees apart.
const LIMIT: i32 = 100;
const STEP: i32 = 5;

struct Edges {
    columns: Vec<Vec<usize>>,
    height: usize,
}

impl Edges {
    fn from_page(page: &RgbImage) -> Option<Self> {
        let (w, h) = page.dimensions();
        if w < 200 || h < 160 || w.max(h) / w.min(h) > 6 {
            return None;
        }
        let scale = (1000.0 / w as f32).min(1500.0 / h as f32).min(1.);
        let (w, h) = (
            (w as f32 * scale).round() as u32,
            (h as f32 * scale).round() as u32,
        );
        let reduced = imageops::thumbnail(page, w, h);
        // Only vote from patches with a paper-like background. A large
        // photograph or dark scanner bed can coexist with useful text.
        const TILE: u32 = 32;
        let stride = w.div_ceil(TILE);
        let tile = |x: u32, y: u32| ((y / TILE) * stride + x / TILE) as usize;
        let mut paper = vec![(0u32, 0u32); (stride * h.div_ceil(TILE)) as usize];
        let mut gray = Vec::with_capacity((w * h) as usize);
        for (x, y, pixel) in reduced.enumerate_pixels() {
            let [r, g, b] = pixel.0.map(u16::from);
            let intensity = ((r + 2 * g + b) / 4) as u8;
            gray.push(intensity);
            if intensity >= 160 {
                let (light, count) = &mut paper[tile(x, y)];
                *light += u32::from(intensity);
                *count += 1;
            }
        }
        // Estimate the paper level within each tile. A single global cutoff
        // loses text under shadows or mistakes an entire margin for ink.
        let cutoff: Vec<u8> = paper
            .into_iter()
            .map(|(light, count)| {
                if count >= TILE * TILE / 2 {
                    (light / count - 50).min(190) as u8
                } else {
                    0
                }
            })
            .collect();
        // Ignore scanner borders. Keep upper and lower edges of strokes in
        // separate halves of the histogram so they cannot cancel.
        let (left, top) = (w / 40, h / 40);
        let mut columns = Vec::with_capacity(w as usize);
        let mut count = 0;
        let mut occupied = 0;
        // The maximal shift is tan(5°) * w, strictly less than w / 10.
        let pad = w as usize / 10 + 2;
        let height = h as usize + 2 * pad;
        for x in left..w - left {
            let mut edges = Vec::new();
            let mut previous = None;
            for y in top..h - top {
                let threshold = cutoff[tile(x, y)];
                if threshold == 0 {
                    previous = None;
                    continue;
                }
                let dark = gray[(y * w + x) as usize] < threshold;
                if previous == Some(!dark) {
                    edges.push(y as usize + pad + if dark { 0 } else { height });
                }
                previous = Some(dark);
            }
            occupied += u32::from(!edges.is_empty());
            count += edges.len();
            columns.push(edges);
        }
        if !(450..=120_000).contains(&count) || occupied < w / 5 {
            return None;
        }
        Some(Self { columns, height })
    }

    fn score(&self, angle: i32, rows: &mut [u32]) -> u64 {
        rows.fill(0);
        let slope = (angle as f32 / 20.).to_radians().tan();
        for (x, edges) in self.columns.iter().enumerate() {
            let shift = (slope * x as f32).round() as isize;
            for &y in edges {
                rows[(y as isize + shift) as usize] += 1;
            }
        }
        // Count pairs of aligned edges. Clipping tall peaks would reward a
        // slight tilt on forms where horizontal lines span the whole page.
        rows.iter().map(|&n| u64::from(n).pow(2)).sum()
    }

    fn multiple_lines(&self, angle: i32, rows: &mut [u32]) -> bool {
        self.score(angle, rows);
        // A single sloping rule can generate a very sharp peak. Require
        // evidence outside the strongest narrow strip of the page as well.
        let (upper, lower) = rows.split_at(self.height);
        let bands = self.height.div_ceil(24);
        let mut total = 0u64;
        let mut previous = 0;
        let mut strongest = 0;
        for (a, b) in upper.chunks(bands).zip(lower.chunks(bands)) {
            let energy: u64 = a
                .iter()
                .chain(b)
                .map(|&n| u64::from(n) * u64::from(n.saturating_sub(1)))
                .sum();
            total += energy;
            strongest = strongest.max(previous + energy);
            previous = energy;
        }
        strongest * 5 < total * 4
    }
}

/// Signed clockwise correction. A weak, nearly level, or out-of-range
/// optimum leaves the original pixels untouched.
pub(super) fn estimate(page: &RgbImage) -> f32 {
    let Some(edges) = Edges::from_page(page) else {
        return 0.;
    };
    let mut rows = vec![0; 2 * edges.height];
    let mut score = |angle| edges.score(angle, &mut rows);
    let mut sweep: Vec<_> = (-LIMIT..=LIMIT)
        .step_by(STEP as usize)
        .map(|angle| (score(angle), angle))
        .collect();
    let level = sweep[sweep.len() / 2].0;
    sweep.sort_unstable();
    let median = sweep[sweep.len() / 2].0;
    let (_, coarse) = sweep[sweep.len() - 1];
    let (peak, angle) = ((coarse - STEP + 1).max(-LIMIT)..=(coarse + STEP - 1).min(LIMIT))
        .map(|angle| (score(angle), angle))
        .max()
        .unwrap();
    if angle.abs() < STEP
        || angle.abs() == LIMIT
        || peak * 10 < median * 14
        || peak * 10 < level * 11
        || !edges.multiple_lines(angle, &mut rows)
    {
        return 0.;
    }
    angle as f32 / 20.
}
