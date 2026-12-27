//! Each client runs in its own supervised process group. The parent reports
//! all results, including failures, after every supervisor has cleaned up.
pub(crate) mod driver;
pub(crate) mod harness;
pub(crate) mod plan;
mod report;
mod scenarios;

use crate::{http, ios, web};
use anyhow::{bail, ensure, Context, Result};
use harness::Library;
use plan::Suite;
use rustix::process::{
    getppid, kill_process, kill_process_group, test_kill_process_group, Pid, Signal,
};
use signal_hook::{
    consts::{SIGHUP, SIGINT, SIGTERM},
    flag,
};
use std::{
    env, fs,
    io::{self, Seek},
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

    fn targets(self) -> &'static [&'static str] {
        match self {
            Self::Http => &["http"],
            Self::Web => &["web"],
            Self::Ios => &["iphone", "ipad"],
        }
    }

    fn parse() -> Result<(Vec<Self>, Suite)> {
        let mut all = false;
        let mut clients = Vec::new();
        let mut ids = vec![];
        let mut list = false;
        let mut shared_only = false;
        let mut args = env::args().skip(1);
        while let Some(arg) = args.next() {
            let client = match arg.as_str() {
                "--list" => {
                    list = true;
                    continue;
                }
                "--scenario" => {
                    ids.push(args.next().context("--scenario requires a scenario ID")?);
                    continue;
                }
                "--scenarios-only" => {
                    shared_only = true;
                    continue;
                }
                "--http" => Self::Http,
                "--web" | "--web-ui" => Self::Web,
                "--ios" | "--ios-ui" => Self::Ios,
                "--all" => {
                    all = true;
                    continue;
                }
                "--nocapture" | "--test-threads=1" | "--quiet" | "-q" => continue,
                "--help" | "-h" => {
                    println!("cargo e2e [--http] [--web] [--ios] [--scenario ID ...] [--scenarios-only] [--list]\n\
                    Runs all clients in parallel and each client serially.\n\
                    --list            List shared scenarios without launching clients\n\
                    --scenario ID     Run setup and a workflow on all selected clients (repeatable)\n\
                    --scenarios-only  Run the shared workflows without client diagnostics");
                    return Ok((vec![], Suite::load(&[], true)?));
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
        let suite = Suite::load(&ids, shared_only)?;
        if list {
            for (id, s) in &suite.scenarios {
                let kind = if s.setup { ", shared setup" } else { "" };
                println!("{id:<20} {} ({} steps{kind})", s.name, s.steps.len());
            }
            clients.clear();
        }
        Ok((clients, suite))
    }

    fn internal() -> Result<Self> {
        let name = env::var("LOOM_E2E_CLIENT")?;
        Self::ALL
            .into_iter()
            .find(|c| c.name() == name)
            .context("invalid test client")
    }

    fn command(self) -> Result<Command> {
        let mut cmd = Command::new(env::current_exe()?);
        for (k, _) in env::vars_os().filter(|(k, _)| k.to_string_lossy().starts_with("LOOM_")) {
            cmd.env_remove(k);
        }
        cmd.env("LOOM_E2E_CLIENT", self.name());
        Ok(cmd)
    }

    async fn run(self, root: &Path, suite: &Suite) -> Result<()> {
        for &target in self.targets() {
            // Both simulator sizes must see an empty library and perform
            // their own uploads. They only reuse the Xcode build products.
            let directory = if self == Self::Ios { target } else { "library" };
            let mut lib = Library::for_scenarios(root, directory).await?;
            match self {
                Self::Http => {
                    scenarios::run(
                        target,
                        &mut lib,
                        suite,
                        scenarios::Driver::Http(http::Session::default()),
                    )
                    .await?;
                    if suite.diagnostics {
                        drop(lib);
                        // Separate HTTP goldens depend on exact model calls and metrics.
                        let regression = Library::for_regressions(root).await?;
                        http::regressions(&regression).await?;
                    }
                }
                Self::Web => {
                    web::run(&mut lib, suite).await?;
                    lib.verify_corpus().await?;
                }
                Self::Ios => ios::run(lib, target, suite).await?,
            }
        }
        Ok(())
    }
}

pub(crate) fn run() -> Result<()> {
    if let Some(dir) = env::var_os("LOOM_E2E_WORKER") {
        let root = PathBuf::from(dir);
        ensure!(root.join(".test-only").is_file(), "missing test sandbox");
        let client = Client::internal()?;
        let suite: Suite =
            serde_json::from_reader(io::stdin().lock()).context("read selected scenarios")?;
        return tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .enable_all()
            .build()?
            .block_on(client.run(&root, &suite));
    }

    let stop = Arc::new(AtomicBool::new(false));
    for signal in [SIGINT, SIGTERM, SIGHUP] {
        flag::register(signal, stop.clone())?;
    }
    if let Ok(parent) = env::var("LOOM_E2E_LAUNCHER") {
        let launcher = Pid::from_raw(parent.parse()?).context("invalid launcher")?;
        return supervise(Client::internal()?, launcher, &stop);
    }

    let (clients, suite) = Client::parse()?;
    if clients.is_empty() {
        return Ok(());
    }
    let started = Instant::now();
    let targets: Vec<_> = clients
        .iter()
        .flat_map(|client| client.targets().iter().copied())
        .collect();
    let report = &report::Report::default();
    let mut failed = Vec::new();
    thread::scope(|scope| {
        let handles: Vec<_> = clients
            .into_iter()
            .map(|client| {
                let stop = stop.clone();
                let selection = &suite;
                (
                    client,
                    scope.spawn(move || launch(client, selection, &stop, report)),
                )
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
    let coverage = report.show(&suite, &targets);
    ensure!(
        failed.is_empty(),
        "Loom E2E failed after {elapsed:.2}s: {}",
        failed.join(", ")
    );
    coverage?;
    let targets = targets.len();
    println!(
        "Loom E2E passed in {elapsed:.2}s (shared scenarios: {}, targets: {targets})",
        suite.scenarios.len()
    );
    Ok(())
}

fn launch(client: Client, suite: &Suite, stop: &AtomicBool, report: &report::Report) -> Result<()> {
    // Anonymous output survives until read, with no file to leak on interruption.
    let log = tempfile::tempfile()?;
    // The supervisor passes stdin through to the Rust worker. Give every
    // worker an independent cursor over the parent's validated selection.
    let mut selection = tempfile::tempfile()?;
    serde_json::to_writer(&mut selection, suite)?;
    selection.rewind()?;
    let start = Instant::now();
    eprintln!("[{}] starting isolated library", client.name());
    let mut supervisor = client
        .command()?
        .env("LOOM_E2E_LAUNCHER", std::process::id().to_string())
        .stdin(selection)
        .stdout(log.try_clone()?)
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
    report.collect(log)?;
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
    let mut worker = client
        .command()?
        .stdout(std::io::stderr())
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
        thread::sleep(Duration::from_millis(50));
    }
    // Let Playwright close Chrome and Xcode end the session before a forced
    // stop. The supervisor also removes an interrupted worker's simulator.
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
    let status = worker.wait();
    // Preserve completed rows even when simulator cleanup fails. A broken
    // report pipe must also leave cleanup running.
    let results = report::relay(&root);
    if client == Client::Ios {
        ios::cleanup(&root)?;
    }
    results?;
    temp.close().context("remove test library")?;
    let status = status?;
    ensure!(
        status.success() && !stop.load(Ordering::Relaxed),
        "{} tests failed ({status})",
        client.name()
    );
    Ok(())
}
