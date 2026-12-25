//! A library-local FIFO carries wakeups, never documents or job state.
//! An independent lock waiter also catches writers that die before signaling
//! a commit, including a writer that was already running when Core started.
use super::bulk;
use crate::{worker::wait_for, App};
use anyhow::{ensure, Context, Result};
use nix::{sys::stat::Mode, unistd::mkfifo};
use rustix::{
    fs::{open, OFlags},
    io::Errno,
};
use std::{
    fs::File,
    io::{ErrorKind, Write},
    num::NonZeroU16,
    os::unix::fs::FileTypeExt,
    path::Path,
    time::Duration,
};
use tokio::{io::AsyncReadExt, net::unix::pipe::Receiver};

const FIFO: &str = "refresh.pipe";
pub(super) const START: u8 = b'+';
pub(super) const COMMIT: u8 = b'.';
const FLAGS: OFlags = OFlags::NONBLOCK
    .union(OFlags::CLOEXEC)
    .union(OFlags::NOFOLLOW);

fn writer(path: &Path) -> Result<Option<File>> {
    match open(path, FLAGS | OFlags::WRONLY, rustix::fs::Mode::empty()) {
        Ok(fd) => {
            let file = File::from(fd);
            ensure!(
                file.metadata()?.file_type().is_fifo(),
                "Invalid refresh pipe"
            );
            Ok(Some(file))
        }
        // An offline CLI is allowed. Core registers the pipe before its
        // startup scans and checks whether refresh.watch is already held.
        Err(Errno::NOENT | Errno::NXIO) => Ok(None),
        Err(e) => Err(e.into()),
    }
}

// Reopen on each commit in case Core restarted during a long batch.
pub(super) fn signal(dir: &Path, event: u8) -> Result<()> {
    if let Some(mut pipe) = writer(&dir.join(FIFO))? {
        match pipe.write_all(&[event]) {
            // A full pipe already has a wakeup pending. If Core exited,
            // its next startup will catch up from SQLite.
            Err(e) if e.kind() == ErrorKind::BrokenPipe => (),
            Err(e) if e.kind() == ErrorKind::WouldBlock && event == COMMIT => (),
            result => result?,
        }
    }
    Ok(())
}

pub fn listen(app: App, resume: bool, port: Option<NonZeroU16>) -> Result<()> {
    let path = app.dir.join(FIFO);
    match mkfifo(&path, Mode::S_IRUSR | Mode::S_IWUSR) {
        Ok(()) | Err(nix::errno::Errno::EEXIST) => (),
        Err(e) => return Err(e.into()),
    }
    let mut input = Receiver::from_owned_fd(open(
        &path,
        FLAGS | OFlags::RDONLY,
        rustix::fs::Mode::empty(),
    )?)?;
    // Keep the read end asleep instead of getting EOF between CLI runs.
    let keep_open = writer(&path)?.context("Missing refresh pipe")?;
    let changed = app.refresh_wake.clone();
    let writer_active = changed.clone();
    let core = app.clone();
    tokio::spawn(async move {
        let _keep_open = keep_open;
        let mut buf = [0; 256];
        loop {
            match input.read(&mut buf).await {
                Ok(n) if n > 0 => {
                    if buf[..n].contains(&START) {
                        writer_active.notify_one();
                    }
                    if buf[..n].contains(&COMMIT) {
                        core.wake.notify_one();
                        core.image_cleanup.notify_one();
                    }
                }
                result => {
                    eprintln!("Refresh signal read error: {result:?}");
                    tokio::time::sleep(Duration::from_secs(1)).await;
                    writer_active.notify_one();
                }
            }
        }
    });
    let legacy = port
        .map(|port| app.models.client().legacy_refresh(port))
        .transpose()?;
    tokio::spawn(async move {
        loop {
            let retry =
                match bulk::after_writer(&app, resume || port.is_some(), legacy.as_ref()).await {
                    Ok(()) => None,
                    Err(e) => {
                        eprintln!("Bulk OCR recovery: {e:#}");
                        Some(Duration::from_secs(30))
                    }
                };
            wait_for(&changed, retry).await;
        }
    });
    Ok(())
}
