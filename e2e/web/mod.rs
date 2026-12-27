//! Playwright drives the same server that owns this worker's SQLite library.
use crate::{
    harness::{Library, API_PREFIX},
    plan::Suite,
    runner::driver,
};
use anyhow::{Context, Result};
use std::{env, path::Path, process::Command};

pub async fn run(lib: &mut Library, suite: &Suite) -> Result<()> {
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
    let shared = "Loom scenario driver$";
    if !suite.diagnostics {
        tests.args(["--grep", shared]);
    } else if let Ok(pattern) = env::var("E2E_WEB_GREP") {
        // A browser diagnostic filter must never skip the shared workflows.
        tests.arg("--grep").arg(format!("{shared}|(?:{pattern})"));
    }
    driver::run(tests, "web", lib, suite).await
}
