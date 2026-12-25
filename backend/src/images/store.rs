//! An image exists on disk only while a checkpoint references it or its
//! SHA-256 has a durable task. The same task covers abandoned writes and
//! last-reference deletes. Recovery does not need the lost OCR response.
use crate::App;
use anyhow::{ensure, Context, Result};
use rusqlite::{Connection, Transaction, TransactionBehavior};
use rustix::{
    fs::{mkdirat, open, openat, unlinkat, AtFlags, Mode, OFlags},
    io::Errno,
};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs::File,
    io::{self, Read, Write},
    path::Path,
    time::Duration,
};

pub fn init(c: &Connection) -> Result<()> {
    let tx = Transaction::new_unchecked(c, TransactionBehavior::Immediate)?;
    if !tx.column_exists(None, "document_images", "sha256")? {
        tx.execute_batch(include_str!("hash.sql"))?;
    }
    tx.execute_batch(include_str!("tasks.sql"))?;
    tx.commit()?;
    Ok(())
}

pub fn valid_hash(hash: &str) -> bool {
    hash.len() == 64
        && hash
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn verify(hash: &str, png: &[u8]) -> Result<()> {
    ensure!(
        png.len() >= 45
            && png.starts_with(b"\x89PNG\r\n\x1a\n\0\0\0\rIHDR")
            && png.ends_with(b"\0\0\0\0IEND\xaeB\x60\x82")
            && format!("{:x}", Sha256::digest(png)) == hash,
        "Invalid OCR PNG or SHA-256"
    );
    Ok(())
}

fn read_flags() -> OFlags {
    OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::CLOEXEC | OFlags::NONBLOCK
}

// Use directory handles and never follow symlinks, including at intermediate
// path components. A concurrent mkdir may not have synced its parent yet.
fn directory(parent: &File, name: &str, create: bool) -> Result<File> {
    if create {
        match mkdirat(parent, name, Mode::RWXU) {
            Ok(()) | Err(Errno::EXIST) => (),
            Err(e) => return Err(e.into()),
        }
        parent.sync_all()?;
    }
    Ok(openat(
        parent,
        name,
        read_flags() | OFlags::DIRECTORY,
        Mode::empty(),
    )?
    .into())
}

fn images(root: &Path, create: bool) -> Result<File> {
    let data = open(root, read_flags() | OFlags::DIRECTORY, Mode::empty())?;
    directory(&data.into(), "images", create)
}

fn existing(parent: &File, name: &str) -> Result<Option<File>> {
    match openat(parent, name, read_flags(), Mode::empty()) {
        Ok(fd) => {
            let file = File::from(fd);
            ensure!(file.metadata()?.is_file(), "Expected image file");
            Ok(Some(file))
        }
        Err(Errno::NOENT) => Ok(None),
        Err(e) => Err(e.into()),
    }
}

pub fn load(root: &Path, hash: &str) -> Result<Vec<u8>> {
    ensure!(valid_hash(hash), "Invalid stored image hash");
    let parent = directory(&images(root, false)?, &hash[..1], false)?;
    let mut file = existing(&parent, &format!("{hash}.png"))?.context("Missing stored PNG")?;
    let mut png = Vec::new();
    file.read_to_end(&mut png)?;
    verify(hash, &png)?;
    Ok(png)
}

// Stripe the locks across 16 permanent directories, acquired in lexical order.
// Refresh and import workers lock these same directories. There
// are no per-file lock artifacts and a process exit releases all ownership.
pub struct Batch {
    hashes: BTreeSet<String>,
    locks: BTreeMap<String, File>,
}

impl Batch {
    pub fn reserve(c: &mut Connection, root: &Path, hashes: BTreeSet<String>) -> Result<Self> {
        ensure!(hashes.iter().all(|h| valid_hash(h)), "Invalid image hash");
        let images = images(root, true)?;
        let mut locks = BTreeMap::new();
        for prefix in hashes.iter().map(|h| &h[..1]).collect::<BTreeSet<_>>() {
            let dir = directory(&images, prefix, true)?;
            dir.lock()?;
            locks.insert(prefix.to_owned(), dir);
        }
        let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
        {
            let mut insert = tx.prepare(
                "INSERT INTO pending_image_tasks(sha256) VALUES(?) ON CONFLICT DO NOTHING",
            )?;
            for hash in &hashes {
                insert.execute([hash])?;
            }
        }
        tx.commit()?;
        Ok(Self { hashes, locks })
    }

    // Always verify the incoming bytes, even on a deduplication hit. A file
    // already in place might be an interrupted write from a previous process.
    pub fn put(&self, c: &Connection, hash: &str, png: &[u8]) -> Result<()> {
        ensure!(self.hashes.contains(hash), "Unreserved image");
        verify(hash, png)?;
        let dir = &self.locks[&hash[..1]];
        let name = format!("{hash}.png");
        if let Some(mut file) = existing(dir, &name)? {
            let mut digest = Sha256::new();
            if file.metadata()?.len() == png.len() as u64
                && io::copy(&mut file, &mut digest)? == png.len() as u64
                && format!("{:x}", digest.finalize()) == hash
            {
                file.sync_all()?;
                dir.sync_all()?;
                return Ok(());
            }
            ensure!(!referenced(c, hash)?, "Corrupt referenced image");
            unlinkat(dir, &name, AtFlags::empty())?;
        }
        let mut file = File::from(openat(
            dir,
            &name,
            OFlags::WRONLY | OFlags::CREATE | OFlags::EXCL | OFlags::CLOEXEC,
            Mode::RUSR | Mode::WUSR,
        )?);
        file.write_all(png)?;
        file.sync_all()?;
        dir.sync_all()?;
        Ok(())
    }
}

fn referenced(c: &Connection, hash: &str) -> Result<bool> {
    Ok(c.query_row(
        "SELECT EXISTS(SELECT 1 FROM document_images WHERE sha256=?)",
        [hash],
        |r| r.get(0),
    )?)
}

fn reconcile(c: &mut Connection, images: &File, prefix: &str) -> Result<()> {
    let dir = directory(images, prefix, true)?;
    // This runs on a blocking thread without a SQLite transaction. A writer
    // releasing its lock wakes us even if it exited before its checkpoint.
    dir.lock()?;
    // Re-read tasks AND references after taking the lock. A previous writer
    // may have completed or reused this hash since the first query.
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let hashes = tx
        .prepare("SELECT sha256 FROM pending_image_tasks WHERE sha256 GLOB ?")?
        .query_map([format!("{prefix}*")], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut done = Vec::new();
    let mut failure = None;
    for hash in hashes {
        ensure!(valid_hash(&hash), "Invalid pending image hash");
        if !referenced(&tx, &hash)? {
            match unlinkat(&dir, format!("{hash}.png"), AtFlags::empty()) {
                Ok(()) | Err(Errno::NOENT) => (),
                Err(e) => {
                    failure = Some(e);
                    continue;
                }
            }
        }
        done.push(hash);
    }
    // Also sync after ENOENT. The previous process may have crashed between
    // unlink and syncing the directory. Never acknowledge a failed sync.
    dir.sync_all()?;
    for hash in done {
        tx.execute("DELETE FROM pending_image_tasks WHERE sha256=?", [hash])?;
    }
    tx.commit()?;
    if let Some(e) = failure {
        return Err(e).context("Unlink failed, retaining image task");
    }
    Ok(())
}

fn recover(c: &mut Connection, root: &Path) -> Result<()> {
    let prefixes = c
        .prepare("SELECT DISTINCT substr(sha256,1,1) FROM pending_image_tasks")?
        .query_map([], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut result = Ok(());
    if !prefixes.is_empty() {
        let images = images(root, true)?;
        for prefix in prefixes {
            ensure!(prefix.len() == 1 && prefix.as_bytes()[0].is_ascii_hexdigit());
            // A failed unlink in one shard must not skip the remaining work.
            if let Err(e) = reconcile(c, &images, &prefix) {
                result = Err(e);
            }
        }
    }
    result
}

// Separate from inference so an offline AI host cannot block cleanup.
// Idle libraries sleep indefinitely. Only failed cleanup needs a timer.
pub async fn worker(app: App) {
    loop {
        let root = app.dir.clone();
        let retry = match app.db(move |c| recover(c, &root)).await {
            Ok(()) => None,
            Err(e) => {
                eprintln!("Image recovery will retry: {e:#}");
                Some(Duration::from_secs(5))
            }
        };
        crate::worker::wait_for(&app.image_cleanup, retry).await;
    }
}
