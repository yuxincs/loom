//! Shared pixel transform for recognition and document previews. Angles are
//! clockwise in image coordinates, with the origin at the top left.
use image::{imageops, Rgb, RgbImage};

pub(crate) fn rotate(image: RgbImage, clockwise: u16, deskew: f32) -> RgbImage {
    // Quarter turns are exact permutations. Only fine tilt needs resampling.
    let image = match clockwise {
        90 => imageops::rotate90(&image),
        180 => imageops::rotate180(&image),
        270 => imageops::rotate270(&image),
        _ => image,
    };
    if deskew == 0.0 {
        return image;
    }
    let (sin, cos) = deskew.to_radians().sin_cos();
    let (w, h) = (image.width() as f32, image.height() as f32);
    let width = (w * cos.abs() + h * sin.abs()).ceil();
    let height = (h * cos.abs() + w * sin.abs()).ceil();
    RgbImage::from_fn(width as u32, height as u32, |x, y| {
        // Transform pixel centres back to the source rather than rounding
        // coordinates forward, which would leave holes between text strokes.
        let dx = x as f32 + 0.5 - width / 2.;
        let dy = y as f32 + 0.5 - height / 2.;
        let sx = w / 2. + cos * dx + sin * dy;
        let sy = h / 2. - sin * dx + cos * dy;
        if !(0.0..w).contains(&sx) || !(0.0..h).contains(&sy) {
            return Rgb([255; 3]);
        }
        imageops::interpolate_bilinear(
            &image,
            (sx - 0.5).clamp(0., w - 1.),
            (sy - 0.5).clamp(0., h - 1.),
        )
        .unwrap_or(Rgb([255; 3]))
    })
}
