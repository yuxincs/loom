//! One serial HTTP suite. The outer process owns the test directory even if
//! the suite panics or is interrupted while its fixtures are being created.
#![forbid(unsafe_code)]
mod bm25;
mod collections;
mod corpus;
mod disconnect;
mod duplicates;
mod editing;
mod filenames;
mod harness;
mod ios;
mod legacy;
mod library;
mod mobile;
mod models;
mod orientation;
mod recognition;
mod recovery;
mod reprocess;
mod search_pool;
mod settings;

use anyhow::{ensure, Context, Result};
use harness::Library;
use rustix::process::{getppid, kill_process, kill_process_group, Pid, Signal};
use signal_hook::{
    consts::{SIGHUP, SIGINT, SIGTERM},
    flag,
};
use std::{
    env, fs,
    os::unix::{fs::PermissionsExt, process::CommandExt},
    path::{Path, PathBuf},
    process::Command,
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc,
    },
    time::{Duration, Instant},
};

fn main() -> Result<()> {
    ensure!(
        env::args_os().skip(1).all(|arg| matches!(
            arg.to_str(),
            Some("--nocapture" | "--test-threads=1" | "--quiet" | "-q" | "--ios-ui")
        )),
        "Unsupported argument. The backend suite runs only against its own local fixtures."
    );
    let ios_ui = env::args_os().skip(1).any(|arg| arg == "--ios-ui");
    let started = Instant::now();
    if let Some(root) = env::var_os("LOOM_E2E_WORKER") {
        let root = PathBuf::from(root);
        ensure!(root.join(".test-only").is_file());
        return tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()?
            .block_on(suite(&root, ios_ui));
    }
    let mut child = Command::new(env::current_exe()?);
    if ios_ui {
        child.arg("--ios-ui");
    }
    let stop = Arc::new(AtomicBool::new(false));
    for signal in [SIGINT, SIGTERM, SIGHUP] {
        flag::register(signal, stop.clone())?;
    }
    let launcher = env::var("LOOM_E2E_LAUNCHER").ok();

    // Keep ownership of the library outside both Cargo's foreground process
    // group and the suite. The supervisor also observes an uncatchable kill
    // of the launcher by checking its parent before each poll.
    let Some(launcher) = launcher else {
        let mut supervisor = child
            .env("LOOM_E2E_LAUNCHER", std::process::id().to_string())
            .process_group(0)
            .spawn()?;
        while supervisor.try_wait()?.is_none() {
            if stop.load(Ordering::Relaxed) {
                let _ = kill_process(Pid::from_child(&supervisor), Signal::TERM);
                break;
            }
            std::thread::sleep(Duration::from_millis(50));
        }
        let passed = supervisor.wait()?.success();
        println!(
            "backend end-to-end checks {} in {:.2}s",
            if passed { "passed" } else { "failed" },
            started.elapsed().as_secs_f64()
        );
        if !passed {
            std::process::exit(1);
        }
        return Ok(());
    };
    let parent = Pid::from_raw(launcher.parse()?).context("invalid launcher")?;
    let temp = tempfile::Builder::new()
        .prefix("loom-e2e-")
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir()?;
    let root = temp.path().canonicalize()?;
    fs::File::create_new(root.join(".test-only"))?;
    let mut worker = child
        .env("LOOM_E2E_WORKER", &root)
        .env("TMPDIR", &root)
        .env(
            "INSTA_UPDATE",
            env::var_os("INSTA_UPDATE").unwrap_or_else(|| "no".into()),
        )
        .process_group(0)
        .spawn()?;
    let group = Pid::from_child(&worker);
    while getppid() == Some(parent) && !stop.load(Ordering::Relaxed) && worker.try_wait()?.is_none()
    {
        std::thread::sleep(Duration::from_millis(50));
    }
    // Reap the isolated process group even if a SIGKILL bypassed worker Drop.
    let _ = kill_process_group(group, Signal::KILL);
    let status = worker.wait()?;
    // A forced worker shutdown skips shell traps. Keep the temporary directory
    // alive until we have removed any simulator created by this run.
    if ios_ui {
        ios::cleanup(&root)?;
    }
    temp.close().context("remove test library")?;
    ensure!(
        status.success() && !stop.load(Ordering::Relaxed),
        "backend tests failed ({status})"
    );
    Ok(())
}

async fn suite(root: &Path, ios_ui: bool) -> Result<()> {
    let lib = Library::start(root).await?;
    println!(
        "setup complete: {} uploaded, processed and indexed documents",
        lib.docs.len()
    );
    if ios_ui {
        return ios::run(lib).await;
    }
    // Synchronous ordering includes setup and teardown. No tests share an
    // in-flight request. The destructive checks own a separate library.
    library::documents(&lib).await?;
    library::search(&lib).await?;
    library::metrics(&lib).await?;
    library::models(&lib).await?;
    settings::run(&lib).await?;
    legacy::run(&lib).await?;
    recognition::run(&lib).await?;
    library::fallbacks(&lib).await?;
    disconnect::provider_disconnect(&lib).await?;
    disconnect::stalled_embedding(&lib).await?;
    disconnect::upstream_disconnect(&lib).await?;
    search_pool::run(&lib).await?;
    bm25::run(&lib).await?;
    duplicates::run(&lib).await?;
    editing::run(&lib).await?;
    filenames::run(&lib).await?;
    orientation::run(&lib).await?;
    reprocess::run(&lib).await?;
    recovery::run(&lib).await?;
    collections::run(&lib).await?;
    mobile::run(&lib).await?;
    lib.backend.audit()?;
    Ok(())
}
