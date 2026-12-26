//! Corrections follow the physical page into the modified download, while
//! the first upload and the reader's uncorrected input stay independent.
use super::recovery;
use crate::{
    corpus::Document,
    harness::{Backend, Library},
};
use anyhow::{ensure, Context, Result};
use image::{DynamicImage, GrayImage};
use serde_json::{json, Value};
use std::{fs, time::Duration};

fn correction(page: u32, clockwise: u16, deskew: f32) -> Value {
    json!({"page":page, "clockwise":clockwise, "deskew":deskew, "confidence":0.96875})
}

fn fixture(doc: &Document, corrections: Value) -> (String, Value) {
    let mut record = doc.record.clone();
    record["page_corrections"] = corrections;
    (doc.key(), record)
}

async fn bytes(app: &Backend, doc: &Value, resource: &str) -> Result<Vec<u8>> {
    let path = format!("/documents/{}/{resource}", doc["id"]);
    let revision = doc["revision"].as_str().context("missing revision")?;
    Ok(app
        .get(&path)
        .query(&[("revision", revision)])
        .send()
        .await?
        .error_for_status()?
        .bytes()
        .await?
        .to_vec())
}

fn sample(image: &DynamicImage) -> GrayImage {
    image
        .resize_exact(32, 32, image::imageops::FilterType::Triangle)
        .to_luma8()
}

async fn modified(app: &Backend, doc: &Value, ext: &str) -> Result<Vec<u8>> {
    let data = bytes(app, doc, "file?variant=modified").await?;
    let output = app
        .published_file(doc["id"].as_i64().context("modified document ID")?)
        .await?;
    ensure!(output.extension().and_then(|s| s.to_str()) == Some(ext));
    ensure!(doc["modified"] == true && output.symlink_metadata()?.is_file());
    ensure!(fs::read(&output)? == data);
    let response = app
        .get(&format!("/documents/{}/file?variant=modified", doc["id"]))
        .header("Range", "bytes=1-10")
        .send()
        .await?;
    ensure!(
        response.status() == 206
            && response.headers()["content-type"] == doc["mime"].as_str().unwrap()
    );
    ensure!(response.bytes().await?.as_ref() == &data[1..=10]);
    for page in 1..=doc["pages"].as_u64().context("pages")? {
        // Render the exported PDF separately. A metadata-only test cannot
        // catch an inverted matrix, clipped text, or a repeated rotation.
        let exported = if ext == "pdf" {
            let picture = tokio::process::Command::new("pdftocairo")
                .args([
                    "-png",
                    "-singlefile",
                    "-f",
                    &page.to_string(),
                    "-l",
                    &page.to_string(),
                    "-scale-to",
                    "432",
                ])
                .arg(&output)
                .arg("-")
                .output()
                .await?;
            ensure!(picture.status.success());
            image::load_from_memory(&picture.stdout)?
        } else {
            image::load_from_memory(&data)?
        };
        let url = format!("thumbnail?width=288&page={page}");
        let preview = image::load_from_memory(&bytes(app, doc, &url).await?)?;
        let ratio = |img: &DynamicImage| f64::from(img.width()) / f64::from(img.height());
        ensure!(
            (ratio(&exported) - ratio(&preview)).abs() < 0.015,
            "incorrect export proportions"
        );
        let reference = sample(&preview);
        let ink = reference.iter().map(|&v| u32::from(255 - v)).sum::<u32>();
        let difference = reference
            .iter()
            .zip(sample(&exported).iter())
            .map(|(a, b)| u32::from(a.abs_diff(*b)))
            .sum::<u32>();
        ensure!(
            difference * 2 < ink,
            "export differs from preview: page {page}, error {difference} / ink {ink}"
        );
    }
    Ok(data)
}

async fn preview(app: &Backend, doc: &Value, page: u32, clockwise: u16, skew: f64) -> Result<()> {
    let url = format!("thumbnail?width=288&page={page}");
    let raw = image::load_from_memory(&bytes(app, doc, &format!("{url}&original=true")).await?)?;
    let shown = image::load_from_memory(&bytes(app, doc, &url).await?)?;
    // Every source sheet is portrait 3:4. A quarter turn exchanges its
    // axes, and deskew expands the bounding box before any final scaling.
    ensure!(
        raw.width().abs_diff(raw.height() * 3 / 4) <= 1,
        "transformed original"
    );
    let turned = match clockwise {
        0 => raw,
        90 => raw.rotate90(),
        180 => raw.rotate180(),
        270 => raw.rotate270(),
        _ => unreachable!(),
    };
    let (w, h) = (f64::from(turned.width()), f64::from(turned.height()));
    let (s, c) = skew.abs().to_radians().sin_cos();
    let ratio = (w * c + h * s) / (h * c + w * s);
    ensure!(
        (f64::from(shown.width()) - ratio * f64::from(shown.height())).abs() <= 2.5,
        "incorrect preview bounds on page {page}: {}×{}, expected aspect {ratio}",
        shown.width(),
        shown.height()
    );
    if skew == 0.0 {
        // Dimensions alone cannot distinguish 90 from 270 degrees. Compare
        // coarse luminance to tolerate JPEG compression and resampling.
        let expected = sample(&turned);
        let actual = sample(&shown);
        let difference = |other: &GrayImage| -> u32 {
            actual
                .iter()
                .zip(other.iter())
                .map(|(a, b)| u32::from(a.abs_diff(*b)))
                .sum()
        };
        ensure!(
            difference(&expected) < difference(&image::imageops::rotate180(&expected)),
            "wrong rotation direction on page {page}"
        );
    }
    Ok(())
}

pub async fn run(lib: &Library) -> Result<()> {
    let root = lib.root.join("orientation");
    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let pdf = lib.doc("ledger");
    let png = lib.doc("january");
    let jpeg = lib.doc("hotel");
    let initial = json!([correction(1, 90, 0.0), correction(2, 0, -4.0)]);
    let upside_down = json!([correction(1, 180, 0.0)]);
    lib.fixtures(&[
        fixture(pdf, initial.clone()),
        fixture(png, json!([correction(1, 270, 0.0)])),
        fixture(jpeg, upside_down.clone()),
    ])?;
    let ledger = format!("/documents/{}", app.upload(pdf).await?);
    let invoice = format!("/documents/{}", app.upload(png).await?);
    let hotel = format!("/documents/{}", app.upload(jpeg).await?);
    app.wait(3, 15).await?;
    lib.fixtures(&[])?;
    let before = app.json(&ledger).await?;
    ensure!(before["page_corrections"] == initial);
    for (path, source) in [(&ledger, pdf), (&invoice, png), (&hotel, jpeg)] {
        let doc = app.json(path).await?;
        ensure!(bytes(&app, &doc, "file").await? == source.bytes);
        ensure!(bytes(&app, &doc, "file?variant=original").await? == source.bytes);
    }
    let first_pdf = modified(&app, &before, "pdf").await?;
    // Restore a missing corrected download in the live process from the
    // stored transform, without requiring another extraction or restart.
    let output = app
        .published_file(before["id"].as_i64().context("ledger ID")?)
        .await?;
    ensure!(output == app.root.join("modified/Greenhouse Supply Ledger.pdf"));
    fs::remove_file(&output)?;
    ensure!(bytes(&app, &before, "file?variant=modified").await? == first_pdf);
    ensure!(output.symlink_metadata()?.is_file() && fs::read(output)? == first_pdf);
    let original = lopdf::Document::load_mem(&pdf.bytes)?;
    let corrected = lopdf::Document::load_mem(&first_pdf)?;
    for (n, source_id) in original.get_pages() {
        let original_stream = original.get_page_content(source_id);
        let content = corrected.get_page_content(corrected.get_pages()[&n]);
        ensure!(
            !original_stream.is_empty()
                && content
                    .windows(original_stream.len())
                    .any(|p| p == original_stream),
            "PDF exports should preserve existing text and vector content"
        );
    }
    modified(&app, &app.json(&invoice).await?, "png").await?;
    modified(&app, &app.json(&hotel).await?, "jpg").await?;
    app.stop();

    let app = Backend::start(root.clone(), &lib.runtime.url).await?;
    let saved = app.json(&ledger).await?;
    ensure!(saved["page_corrections"] == initial && saved["revision"] == before["revision"]);
    preview(&app, &saved, 1, 90, 0.0).await?;
    preview(&app, &saved, 2, 0, -4.0).await?;
    preview(&app, &app.json(&invoice).await?, 1, 270, 0.0).await?;
    preview(&app, &app.json(&hotel).await?, 1, 180, 0.0).await?;
    app.stop();

    // Refresh only the transforms. This must replace stale corrections
    // (including an omitted one) even if the transcript is byte-identical.
    let embeddings = || lib.runtime.embeddings.calls.lock().unwrap().len();
    let count = embeddings();
    let updated = json!([correction(1, 270, 0.0), correction(2, 0, 3.5)]);
    lib.fixtures(&[fixture(pdf, updated.clone()), fixture(jpeg, upside_down)])?;
    recovery::bulk(&root, &lib.runtime.url, "--start").await?;
    lib.fixtures(&[])?;
    let app = Backend::start(root, &lib.runtime.url).await?;
    tokio::time::timeout(Duration::from_secs(15), async {
        loop {
            let metrics = app.json("/metrics").await?;
            ensure!(metrics["refresh"]["failed"] == 0);
            if metrics["refresh"]["applied"] == 3 {
                return Ok::<_, anyhow::Error>(());
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    })
    .await??;
    app.wait(3, 15).await?;
    let revised = app.json(&ledger).await?;
    let cleared = app.json(&invoice).await?;
    ensure!(revised["content"] == before["content"] && embeddings() == count);
    ensure!(revised["page_corrections"] == updated && revised["revision"] != before["revision"]);
    ensure!(cleared["page_corrections"] == json!([]));
    ensure!(cleared.get("modified").is_none());
    ensure!(bytes(&app, &cleared, "file?variant=modified").await? == png.bytes);
    let invoice_file = app
        .published_file(cleared["id"].as_i64().context("invoice ID")?)
        .await?;
    ensure!(invoice_file == app.root.join("modified/Orchard Power Invoice.png"));
    ensure!(invoice_file.is_symlink());
    ensure!(modified(&app, &revised, "pdf").await? != first_pdf);
    ensure!(bytes(&app, &revised, "file").await? == pdf.bytes);
    preview(&app, &cleared, 1, 0, 0.0).await?;
    let old = before["revision"]
        .as_str()
        .context("missing old revision")?;
    ensure!(
        app.get(&format!("{ledger}/file?variant=modified&revision={old}"))
            .send()
            .await?
            .status()
            == 409
    );
    ensure!(
        app.get(&format!("{ledger}/thumbnail?revision={old}"))
            .send()
            .await?
            .status()
            == 409
    );
    ensure!(
        app.http
            .put(format!("{}{ledger}/pages", app.url))
            .json(&json!({"revision":old,"pages":[2,1]}))
            .send()
            .await?
            .status()
            == 409
    );

    // Combine a corrected image, two corrected PDF pages and an upright
    // image. Discard page one and move the deskewed page to the front.
    let source = |doc: &Value| json!({"id":doc["id"], "revision":doc["revision"]});
    let photo = app.json(&hotel).await?;
    let sources = [source(&photo), source(&revised), source(&cleared)];
    let merged: Value = app
        .http
        .post(format!("{}/documents/merge", app.url))
        .header("Idempotency-Key", "orientation")
        .json(&json!({"sources":sources}))
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    ensure!(
        merged["page_corrections"]
            == json!([
                correction(1, 180, 0.0),
                correction(2, 270, 0.0),
                correction(3, 0, 3.5)
            ])
    );
    app.wait(4, 15).await?;
    let first_merged = bytes(&app, &merged, "file?variant=original").await?;
    modified(&app, &merged, "pdf").await?;
    let moved: Value = app
        .http
        .put(format!("{}/documents/{}/pages", app.url, merged["id"]))
        .json(&json!({"revision":merged["revision"],"pages":[3,4,2]}))
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    ensure!(moved["page_corrections"] == json!([correction(1, 0, 3.5), correction(3, 270, 0.0)]));
    preview(&app, &moved, 1, 0, 3.5).await?;
    preview(&app, &moved, 2, 0, 0.0).await?;
    preview(&app, &moved, 3, 270, 0.0).await?;
    ensure!(bytes(&app, &moved, "file?variant=original").await? == first_merged);
    ensure!(modified(&app, &moved, "pdf").await? != bytes(&app, &moved, "file").await?);
    app.wait(4, 15).await?;
    app.audit()?;
    println!(
        "ok   orientation, deskew, untouched downloads, correction refresh and page remapping"
    );
    Ok(())
}
