//! Optional iOS UI pass using only the same synthetic, fully indexed library.
use crate::{
    harness::{Backend, Library, API_PREFIX},
    mobile,
};
use anyhow::{ensure, Context, Result};
use std::{path::Path, process::Command};

fn simulators(root: &Path) -> Command {
    let mut command = Command::new("/bin/bash");
    command
        .current_dir(Path::new(env!("CARGO_MANIFEST_DIR")).join(".."))
        .arg("ios/test-simulators.sh")
        .arg(root);
    command
}

pub async fn run(lib: Library) -> Result<()> {
    // A second physical scan with the same OCR exercises text matches on
    // its first upload, exact reuse on its second, and orientation in both.
    let january = lib.doc("january");
    let mut photo = january.clone();
    let mut output = std::io::Cursor::new(Vec::new());
    image::load_from_memory(&photo.bytes)?
        .rotate90()
        .write_to(&mut output, image::ImageFormat::Png)?;
    photo.bytes = output.into_inner();
    ensure!(photo.key() != january.key());
    photo.record["page_corrections"] = serde_json::json!([{
        "page": 1, "clockwise": 270, "confidence": 0.99, "deskew": 0.0
    }]);
    lib.fixtures(&[(photo.key(), photo.record)])?;
    std::fs::write(lib.root.join("scan.png"), photo.bytes)?;
    let root = lib.backend.root.clone();
    lib.backend.stop();
    let client = mobile::https(&root)?;
    let token = mobile::simulator_token(&root)?;
    let (backend, api) = Backend::start_with_tls(&root, &lib.runtime.url).await?;
    backend.wait(lib.docs.len(), 30).await?;
    client
        .get(format!("{api}/documents"))
        .bearer_auth(&token)
        .send()
        .await?
        .error_for_status()?;
    let origin = api
        .strip_suffix(API_PREFIX)
        .context("missing Backend API prefix")?;
    let status = simulators(&lib.root)
        .env("TEST_RUNNER_LOOM_TEST_URL", origin)
        .env("TEST_RUNNER_LOOM_TEST_TOKEN", token)
        .status()?;
    ensure!(status.success(), "iOS UI tests failed ({status})");
    backend.audit()
}

pub fn cleanup(root: &Path) -> Result<()> {
    if root.join("simulator.id").is_file() {
        let status = simulators(root).arg("--cleanup").status()?;
        ensure!(status.success(), "could not remove test simulator");
    }
    Ok(())
}
