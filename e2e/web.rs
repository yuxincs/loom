//! Playwright drives the same server that owns this worker's SQLite library.
use crate::harness::{Library, API_PREFIX};
use anyhow::{ensure, Context, Result};
use std::{env, path::Path, process::Command};

pub fn run(lib: &Library) -> Result<()> {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../e2e/web");
    let origin = lib
        .backend
        .url
        .strip_suffix(API_PREFIX)
        .context("browser origin")?;
    let mut tests = Command::new("npm");
    tests
        .current_dir(&dir)
        .env("LOOM_TEST_ROOT", &lib.root)
        .env("LOOM_TEST_URL", origin)
        .env("PW_TEST_CACHE_DIR", lib.root.join("transform-cache"))
        .env("npm_config_logs_dir", lib.root.join("npm-logs"))
        .args(["--offline", "--no-update-notifier", "test", "--"]);
    // An optional Playwright title or file filter never selects a server.
    if let Some(pattern) = env::var_os("E2E_WEB_GREP") {
        tests.arg("--grep").arg(pattern);
    }
    let result = tests
        .status()
        .context("start Playwright (install e2e/web dependencies with npm ci)")?;
    ensure!(result.success(), "web client failed ({result})");
    Ok(())
}
