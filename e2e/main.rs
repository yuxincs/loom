//! Each client runs in its own supervised process group. The parent reports
//! all results, including failures, after every supervisor has cleaned up.
#![forbid(unsafe_code)]
mod corpus;
mod harness;
mod http;
mod ios;
mod models;
mod plan;
mod web;

use anyhow::{bail, ensure, Context, Result};
use harness::Library;
use rustix::process::{
    getppid, kill_process, kill_process_group, test_kill_process_group, Pid, Signal,
};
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
    thread,
    time::{Duration, Instant},
};

#[derive(Clone, Copy, PartialEq, Eq)]
enum Client {
    Http,
    Web,
    Ios,
}

impl Client {
    const ALL: [Self; 3] = [Self::Http, Self::Web, Self::Ios];

    fn name(self) -> &'static str {
        match self {
            Self::Http => "http",
            Self::Web => "web",
            Self::Ios => "ios",
        }
    }

    fn parse() -> Result<Vec<Self>> {
        let mut all = false;
        let mut clients = Vec::new();
        for arg in env::args().skip(1) {
            let client = match arg.as_str() {
                "--http" => Self::Http,
                "--web" | "--web-ui" => Self::Web,
                "--ios" | "--ios-ui" => Self::Ios,
                "--all" => {
                    all = true;
                    continue;
                }
                "--nocapture" | "--test-threads=1" | "--quiet" | "-q" => continue,
                "--help" | "-h" => {
                    println!("cargo e2e [--http] [--web] [--ios]\nRuns all clients in parallel by default. Each client runs its tests serially.");
                    return Ok(vec![]);
                }
                _ => bail!("Unknown argument {arg}. Use cargo e2e --help"),
            };
            if !clients.contains(&client) {
                clients.push(client);
            }
        }
        // cargo e2e supplies --all as the default. The old backend-test
        // alias supplies no arguments and remains usable without Node or Xcode.
        if clients.is_empty() {
            clients = if all {
                Self::ALL.to_vec()
            } else {
                vec![Self::Http]
            };
        }
        Ok(clients)
    }

    fn command(self) -> Result<Command> {
        let mut cmd = Command::new(env::current_exe()?);
        for (k, _) in env::vars_os().filter(|(k, _)| k.to_string_lossy().starts_with("LOOM_")) {
            cmd.env_remove(k);
        }
        cmd.arg(format!("--{}", self.name()));
        Ok(cmd)
    }

    async fn run(self, root: &Path) -> Result<()> {
        let mut lib = Library::start(root, "library").await?;
        let plan = plan::Plan::prepare(&lib)?;
        println!(
            "[{}] {} documents ready, {} shared scenarios",
            self.name(),
            lib.docs.len(),
            plan.scenarios.len()
        );
        match self {
            Self::Http => {
                http::run(&mut lib, &plan).await?;
                lib.verify_corpus().await?;
                drop(lib);
                // Regression goldens check exact IDs, model calls and metrics.
                // Seed a fresh instance so the common journeys cannot bias them.
                let regression = Library::start(root, "regressions").await?;
                http::regressions(&regression).await
            }
            Self::Web => {
                web::run(&lib)?;
                lib.verify_corpus().await
            }
            Self::Ios => ios::run(lib, &plan).await,
        }
    }
}

fn main() -> Result<()> {
    let clients = Client::parse()?;
    if clients.is_empty() {
        return Ok(());
    }
    let started = Instant::now();
    if let Some(dir) = env::var_os("LOOM_E2E_WORKER") {
        let root = PathBuf::from(dir);
        ensure!(
            clients.len() == 1 && root.join(".test-only").is_file(),
            "missing test sandbox"
        );
        return tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()?
            .block_on(clients[0].run(&root));
    }

    let stop = Arc::new(AtomicBool::new(false));
    for signal in [SIGINT, SIGTERM, SIGHUP] {
        flag::register(signal, stop.clone())?;
    }
    if let Ok(parent) = env::var("LOOM_E2E_LAUNCHER") {
        ensure!(clients.len() == 1);
        let launcher = Pid::from_raw(parent.parse()?).context("invalid launcher")?;
        return supervise(clients[0], launcher, &stop);
    }

    let mut failed = Vec::new();
    thread::scope(|scope| {
        let handles: Vec<_> = clients
            .into_iter()
            .map(|client| {
                let stop = stop.clone();
                (client, scope.spawn(move || launch(client, &stop)))
            })
            .collect();
        for (client, handle) in handles {
            if let Err(error) = handle
                .join()
                .unwrap_or_else(|_| Err(anyhow::anyhow!("launcher panicked")))
            {
                eprintln!("[{}] {error:#}", client.name());
                failed.push(client.name());
            }
        }
    });
    let elapsed = started.elapsed().as_secs_f64();
    ensure!(
        failed.is_empty(),
        "Loom E2E failed after {elapsed:.2}s: {}",
        failed.join(", ")
    );
    println!("Loom E2E passed in {elapsed:.2}s");
    Ok(())
}

fn launch(client: Client, stop: &AtomicBool) -> Result<()> {
    let start = Instant::now();
    let mut supervisor = client
        .command()?
        .env("LOOM_E2E_LAUNCHER", std::process::id().to_string())
        .process_group(0)
        .spawn()?;
    while supervisor.try_wait()?.is_none() {
        if stop.load(Ordering::Relaxed) {
            let _ = kill_process(Pid::from_child(&supervisor), Signal::TERM);
            break;
        }
        thread::sleep(Duration::from_millis(50));
    }
    let status = supervisor.wait()?;
    let elapsed = start.elapsed().as_secs_f64();
    ensure!(
        status.success() && !stop.load(Ordering::Relaxed),
        "failed after {elapsed:.2}s ({status})"
    );
    println!("[{}] passed in {elapsed:.2}s", client.name());
    Ok(())
}

// Keep the temporary directory owner separate from Cargo and the worker.
// A killed launcher is detected even if the signal cannot be trapped.
fn supervise(client: Client, parent: Pid, stop: &AtomicBool) -> Result<()> {
    let temp = tempfile::Builder::new()
        .prefix(&format!("loom-e2e-{}-", client.name()))
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir()?;
    let root = temp.path().canonicalize()?;
    fs::File::create_new(root.join(".test-only"))?;
    println!("[{}] starting isolated library", client.name());
    let mut worker = client
        .command()?
        .env("LOOM_E2E_WORKER", &root)
        .env("LOOM_E2E_CLIENT", client.name())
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
        thread::sleep(Duration::from_millis(50));
    }
    // Chrome starts a separate process group. Give Playwright time to close
    // its browser (and the iOS shell time to run its EXIT trap) before a
    // forced stop. The worker itself may exit before these descendants do.
    if kill_process_group(group, Signal::TERM).is_ok() {
        let deadline = Instant::now() + Duration::from_secs(5);
        while test_kill_process_group(group).is_ok() {
            worker.try_wait()?;
            if Instant::now() >= deadline {
                let _ = kill_process_group(group, Signal::KILL);
                break;
            }
            thread::sleep(Duration::from_millis(50));
        }
    }
    let status = worker.wait()?;
    if client == Client::Ios {
        ios::cleanup(&root)?;
    }
    temp.close().context("remove test library")?;
    ensure!(
        status.success() && !stop.load(Ordering::Relaxed),
        "{} tests failed ({status})",
        client.name()
    );
    Ok(())
}
