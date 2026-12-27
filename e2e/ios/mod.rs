//! Run XCUITest against the disposable library over authenticated HTTPS.
mod simulator;

pub use simulator::cleanup;

use crate::{
    harness::{Backend, Library, API_PREFIX},
    http::mobile,
    plan::Suite,
    runner::driver,
};
use anyhow::{ensure, Context, Result};
use serde_json::Value;
use std::{fs, path::Path, process::Command};

const SHARED: &str = "testSharedScenarios";
const DIAGNOSTICS: &[&str] = &[
    "testForgetLoginAfterFailedRestore",
    "testLedgerAndStarred",
    "testNativeMergeAndExport",
    "testReaderCache",
    "testVerifyConnectionSecurity",
];

pub async fn run(mut lib: Library, target: &str, suite: &Suite) -> Result<()> {
    let root = lib.backend.root.clone();
    lib.backend.stop();
    let client = mobile::https(&root)?;
    let token = mobile::simulator_token(&root)?;
    let (backend, api) = Backend::start_with_tls(&root, &lib.runtime.url).await?;
    let origin = api
        .strip_suffix(API_PREFIX)
        .context("missing Backend API prefix")?;
    ensure!(
        origin
            .strip_prefix("https://127.0.0.1:")
            .and_then(|s| s.parse::<u16>().ok())
            .is_some_and(|port| port != 0)
            && !token.is_empty(),
        "expected an authenticated loopback test library"
    );
    client
        .get(format!("{api}/documents"))
        .bearer_auth(&token)
        .send()
        .await?
        .error_for_status()?;
    lib.backend = backend;
    let outcome = tests(&mut lib, target, suite, origin, &token).await;
    // Also run after failed setup. The supervisor handles interruptions.
    let removed = cleanup(&lib.root);
    outcome?;
    removed?;
    lib.verify_corpus().await
}

async fn tests(
    lib: &mut Library,
    target: &str,
    suite: &Suite,
    origin: &str,
    token: &str,
) -> Result<()> {
    let root = lib.root.clone();
    let id = simulator::prepare(&root, target)?;
    let xcodebuild = |bundle: &Path, selection: &str| {
        let mut cmd = Command::new("xcodebuild");
        cmd.current_dir(Path::new(env!("CARGO_MANIFEST_DIR")).join(".."))
            .args([
                "-quiet",
                "test",
                "-project",
                "ios/Loom.xcodeproj",
                "-scheme",
                "Loom",
                "-configuration",
                "Debug",
            ])
            .arg("-derivedDataPath")
            .arg(root.join("DerivedData"))
            .arg("-destination")
            .arg(format!("platform=iOS Simulator,id={id}"))
            .arg("-resultBundlePath")
            .arg(bundle)
            .args(["-parallel-testing-enabled", "NO"])
            .arg(format!(
                "-{selection}-testing:LoomUITests/LoomUITests/{SHARED}"
            ))
            .env_remove("TEST_RUNNER_LOOM_TEST_PLAN")
            .env_remove("TEST_RUNNER_LOOM_DRIVER_URL")
            .env("TEST_RUNNER_LOOM_TARGET", target)
            .env("TEST_RUNNER_LOOM_TEST_URL", origin)
            .env("TEST_RUNNER_LOOM_TEST_TOKEN", token);
        cmd
    };
    let shared = root.join(format!("{target}-shared.xcresult"));
    let result = driver::run(xcodebuild(&shared, "only"), target, lib, suite).await;
    verify(&shared, &[SHARED], token, result)?;
    if suite.diagnostics {
        // The IDs now refer to this particular simulator's setup uploads.
        let bundle = root.join(format!("{target}-diagnostics.xcresult"));
        let status = tokio::process::Command::from(xcodebuild(&bundle, "skip"))
            .env(
                "TEST_RUNNER_LOOM_TEST_PLAN",
                fs::read_to_string(root.join("plan.json"))?,
            )
            .kill_on_drop(true)
            .status()
            .await?;
        let result = if status.success() {
            Ok(())
        } else {
            Err(anyhow::anyhow!("{target} diagnostics failed ({status})"))
        };
        verify(&bundle, DIAGNOSTICS, token, result)?;
    }
    println!("Loom UI checks passed on {target}");
    Ok(())
}

fn report(bundle: &Path, kind: &str) -> Result<Value> {
    let output = Command::new("xcrun")
        .args(["xcresulttool", "get", "test-results", kind, "--path"])
        .arg(bundle)
        .output()?;
    ensure!(output.status.success(), "could not read XCTest {kind}");
    Ok(serde_json::from_slice(&output.stdout)?)
}

fn passed(node: &Value, method: &str) -> bool {
    (node["result"] == "Passed"
        && [&node["name"], &node["nodeIdentifier"]]
            .into_iter()
            .filter_map(Value::as_str)
            .any(|n| n.trim_end_matches("()").rsplit('/').next() == Some(method)))
        || node["children"]
            .as_array()
            .is_some_and(|children| children.iter().any(|child| passed(child, method)))
}

fn verify(bundle: &Path, methods: &[&str], token: &str, outcome: Result<()>) -> Result<()> {
    if let Err(error) = outcome {
        if let Ok(summary) = report(bundle, "summary") {
            for failure in summary["testFailures"].as_array().into_iter().flatten() {
                if let Some(reason) = failure["failureText"].as_str() {
                    eprintln!("{}", reason.replace(token, "[redacted]"));
                }
            }
        }
        return Err(error);
    }
    // Xcode can report success after discovering zero tests.
    let tree = report(bundle, "tests")?;
    let nodes = tree["testNodes"]
        .as_array()
        .context("missing XCTest results")?;
    for method in methods {
        ensure!(
            nodes.iter().any(|node| passed(node, method)),
            "XCTest did not pass {method}"
        );
    }
    Ok(())
}
