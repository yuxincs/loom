//! Manage one disposable simulator at a time, including interrupted runs.
use crate::corpus;
use anyhow::{bail, ensure, Context, Result};
use serde_json::Value;
use std::{fs, io, path::Path, process::Command};
use uuid::Uuid;

const MARKER: &str = "simulator.nonce";
const FILES: &str = "com.apple.DocumentsApp";

fn simctl(args: &[&str]) -> Result<String> {
    let output = Command::new("xcrun").arg("simctl").args(args).output()?;
    if !output.status.success() {
        if args[0] == "bootstatus" {
            let log = String::from_utf8_lossy(&output.stdout);
            for line in log.lines().skip(log.lines().count().saturating_sub(12)) {
                eprintln!("{line}");
            }
        }
        bail!(
            "simctl {} failed ({}): {}",
            args[0],
            output.status,
            String::from_utf8_lossy(&output.stderr).trim()
        );
    }
    Ok(String::from_utf8(output.stdout)?.trim().to_owned())
}

pub(super) fn prepare(root: &Path, target: &str) -> Result<String> {
    let model = match target {
        "iphone" => "iPhone-17-Pro",
        "ipad" => "iPad-Air-11-inch-M3",
        _ => bail!("unsupported simulator target"),
    };
    ensure!(
        root.join(".test-only").is_file() && !root.join(MARKER).try_exists()?,
        "expected a fresh test sandbox"
    );
    println!("Testing Loom on {model}");

    // Record the unique name before create. The supervisor can recover even
    // if the worker exits before simctl prints its new device ID.
    let nonce = Uuid::new_v4();
    let temp = root.join("simulator.new");
    fs::write(&temp, nonce.to_string())?;
    fs::rename(temp, root.join(MARKER))?;
    let id = simctl(&[
        "create",
        &format!("Loom-E2E-{nonce}"),
        &format!("com.apple.CoreSimulator.SimDeviceType.{model}"),
    ])?;
    Uuid::parse_str(&id).context("invalid simulator ID")?;
    simctl(&["bootstatus", &id, "-b"])?;
    let cert = root.join(target).join("root.cer");
    simctl(&[
        "keychain",
        &id,
        "add-root-cert",
        cert.to_str().context("invalid certificate path")?,
    ])?;
    let uploads = root.join("uploads");
    let scan = uploads.join(corpus::SCAN);
    ensure!(scan.symlink_metadata()?.is_file(), "missing test scan");
    simctl(&["addmedia", &id, scan.to_str().context("invalid scan path")?])?;
    stage_files(&id, &uploads)?;
    Ok(id)
}

fn stage_files(id: &str, uploads: &Path) -> Result<()> {
    // Let Files initialize On My iPhone / On My iPad without any app changes.
    simctl(&["launch", id, FILES])?;
    let groups = simctl(&["get_app_container", id, FILES, "groups"])?;
    let path = groups
        .lines()
        .find_map(|line| line.strip_prefix("group.com.apple.FileProvider.LocalStorage\t"))
        .context("missing local Files container")?;
    let container = Path::new(path.trim()).canonicalize()?;
    let storage = container.join("File Provider Storage");
    ensure!(
        container.parent().is_some_and(
            |parent| parent.ends_with(Path::new(id).join("data/Containers/Shared/AppGroup"))
        ) && storage.symlink_metadata()?.is_dir(),
        "local Files storage unavailable on the temporary simulator"
    );
    for name in corpus::files() {
        let source = uploads.join(name);
        ensure!(
            source.file_name().is_some_and(|file| file == name)
                && source.symlink_metadata()?.is_file(),
            "invalid picker fixture"
        );
        io::copy(
            &mut fs::File::open(source)?,
            &mut fs::File::create_new(storage.join(name))?,
        )?;
    }
    Ok(())
}

pub fn cleanup(root: &Path) -> Result<()> {
    let marker = root.join(MARKER);
    if !marker.try_exists()? {
        return Ok(());
    }
    ensure!(
        root.join(".test-only").is_file() && marker.symlink_metadata()?.is_file(),
        "expected a test sandbox"
    );
    let nonce = Uuid::parse_str(&fs::read_to_string(&marker)?)?;
    let name = format!("Loom-E2E-{nonce}");
    let report: Value = serde_json::from_str(&simctl(&["list", "devices", "--json"])?)?;
    let mut devices = report["devices"]
        .as_object()
        .context("missing simulator list")?
        .values()
        .filter_map(Value::as_array)
        .flatten()
        .filter(|device| device["name"] == name);
    if let Some(device) = devices.next() {
        ensure!(
            devices.next().is_none(),
            "refusing to remove ambiguous test simulator"
        );
        let id = device["udid"].as_str().context("missing simulator ID")?;
        Uuid::parse_str(id)?;
        let _ = simctl(&["shutdown", id]);
        simctl(&["delete", id])?;
    }
    fs::remove_file(marker)?;
    Ok(())
}
