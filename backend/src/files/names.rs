//! A title is user data, never a path. Both published files and reservations
//! take part in collision checks, including work left by a stopped process.
use super::{output_mime, remove, suffix};
use anyhow::{ensure, Context, Result};
use rusqlite::{params, Connection, Transaction, TransactionBehavior};
use std::{
    fs,
    io::ErrorKind,
    os::unix::fs::MetadataExt,
    path::{Path, PathBuf},
};
use unicode_normalization::UnicodeNormalization;
use unicode_segmentation::UnicodeSegmentation;

fn key(name: &str) -> String {
    name.nfc().flat_map(char::to_lowercase).collect()
}

fn shorten(text: &str, budget: usize) -> &str {
    let end = text
        .grapheme_indices(true)
        .find(|(i, g)| i + g.len() > budget)
        .map_or(text.len(), |(i, _)| i);
    text[..end].trim_end_matches(|c: char| c.is_whitespace() || c == '.')
}

pub(crate) fn filename(title: &str, source_mime: &str, output: &str) -> String {
    let replace = |c: char| {
        if matches!(c, '/' | '\\' | ':') || c.is_control() {
            '-'
        } else {
            c
        }
    };
    let clean: String = title.chars().map(replace).collect();
    let trim = |c: char| c.is_whitespace() || c == '.';
    let mut stem = clean.trim_matches(trim);
    let ext = suffix(output);
    while let Some((prefix, maybe)) = stem.rsplit_once('.') {
        if !maybe.eq_ignore_ascii_case(ext)
            && !maybe.eq_ignore_ascii_case(suffix(source_mime))
            && !(ext == "jpg" && maybe.eq_ignore_ascii_case("jpeg"))
            && !(matches!(source_mime, "image/heic" | "image/heif")
                && matches!(maybe.to_ascii_lowercase().as_str(), "heic" | "heif"))
        {
            break;
        }
        stem = prefix.trim_matches(trim);
    }
    let stem = shorten(stem, 240);
    let stem = if stem.is_empty() { "Untitled" } else { stem };
    format!("{stem}.{ext}")
}

pub(super) fn path(dir: &Path, name: &str) -> Result<PathBuf> {
    ensure!(
        !name.is_empty()
            && !name.starts_with('.')
            && !name.contains(['/', '\\', ':'])
            && !name.chars().any(char::is_control)
            && name.len() <= 255,
        "Invalid managed file name"
    );
    Ok(dir.join("modified").join(name))
}

pub(crate) fn schema(c: &mut Connection, dir: &Path) -> Result<()> {
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let migrate =
        tx.table_exists(None, "pending_files")? && !tx.table_exists(None, "modified_files")?;
    if migrate {
        tx.execute_batch(
            "DROP TRIGGER IF EXISTS files_change; DROP TRIGGER IF EXISTS files_delete;",
        )?;
    }
    tx.execute_batch(include_str!("names.sql"))?;
    if migrate {
        // A committed ID-based output is reusable. If an old job was in
        // flight its output may be stale, so retain ownership but rebuild.
        let mut rows = tx.prepare(
            "SELECT id,path,mime,page_corrections FROM documents
             WHERE NOT EXISTS(SELECT 1 FROM pending_files WHERE document_id=id)",
        )?;
        let mut active = rows.query([])?;
        while let Some(row) = active.next()? {
            let id: i64 = row.get(0)?;
            let source: String = row.get(1)?;
            let mime: String = row.get(2)?;
            let map: Option<String> = row.get(3)?;
            let name = format!("{id}.{}", suffix(output_mime(&mime, map.as_deref())));
            let revision = crate::compose::revision(&source, map.as_deref());
            tx.execute(
                "INSERT INTO modified_files(document_id,name,name_key,base_key,revision)
                        VALUES(?1,?2,?2,?2,?3)",
                params![id, name, revision],
            )?;
        }
        let mut old = tx.prepare("SELECT document_id FROM pending_files")?;
        for id in old.query_map([], |r| r.get::<_, i64>(0))? {
            let id = id?;
            for ext in ["pdf", "jpg", "png", "heic", "heif", "csv", "bin"] {
                let name = format!("{id}.{ext}");
                if exists(&path(dir, &name)?)? {
                    tx.execute(
                        "INSERT INTO pending_file_names(document_id,name,name_key,base_key)
                                VALUES(?1,?2,?2,?2)",
                        params![id, name],
                    )?;
                }
            }
        }
        tx.execute(
            "INSERT INTO pending_files(document_id) SELECT document_id FROM modified_files",
            [],
        )?;
    }
    tx.commit()?;
    Ok(())
}

fn exists(path: &Path) -> Result<bool> {
    match path.symlink_metadata() {
        Ok(_) => Ok(true),
        Err(e) if e.kind() == ErrorKind::NotFound => Ok(false),
        Err(e) => Err(e.into()),
    }
}

pub(super) struct Target {
    name: String,
    key: String,
    base: String,
    replace: bool,
    pub path: PathBuf,
}

impl Target {
    // PUBLICATION serializes all name allocation. Reserve a new path before
    // any rename. Replaying a pending operation can reuse its own claim.
    pub(super) fn reserve(c: &Connection, dir: &Path, id: i64, filename: &str) -> Result<Self> {
        let (stem, ext) = filename
            .rsplit_once('.')
            .context("Missing file extension")?;
        let base = key(filename);
        let mut occupied = c.prepare(
            "SELECT document_id,name FROM modified_files WHERE name_key=?1
             UNION ALL SELECT document_id,name FROM pending_file_names WHERE name_key=?1",
        )?;
        for number in 1_u64.. {
            let name = if number == 1 {
                filename.to_owned()
            } else {
                let extra = format!(" ({number})");
                format!("{}{}.{ext}", shorten(stem, 240 - extra.len()), extra)
            };
            let key = key(&name);
            let target = path(dir, &name)?;
            let mut owners = occupied.query([&key])?;
            let mut ours = false;
            let mut taken = false;
            while let Some(owner) = owners.next()? {
                if owner.get::<_, i64>(0)? == id {
                    let old: String = owner.get(1)?;
                    if old == name {
                        ours = true;
                    } else if let (Ok(a), Ok(b)) = (
                        path(dir, &old)?.symlink_metadata(),
                        target.symlink_metadata(),
                    ) {
                        // A capitalization change may be another spelling
                        // of our old path, or a distinct, unrelated file.
                        ours |= (a.dev(), a.ino()) == (b.dev(), b.ino());
                    }
                } else {
                    taken = true;
                }
            }
            drop(owners);
            if taken || (!ours && exists(&target)?) {
                continue;
            }
            c.execute(
                "INSERT INTO pending_file_names(document_id,name,name_key,base_key)
                 VALUES(?,?,?,?) ON CONFLICT(name) DO NOTHING",
                params![id, name, key, base],
            )?;
            return Ok(Self {
                name,
                key,
                base,
                replace: ours,
                path: target,
            });
        }
        unreachable!()
    }
}

// This is invoked under an immediate transaction after the input revision
// and title have been checked again. The durable claims are removed only
// when the enclosing task commits, after the directory has been synced.
pub(super) fn publish(
    tx: &Transaction,
    dir: &Path,
    id: i64,
    temp: &Path,
    output: Option<&Target>,
    revision: &str,
) -> Result<bool> {
    let mut names = tx.prepare(
        "SELECT name,name_key,base_key FROM pending_file_names WHERE document_id=?1
         UNION SELECT name,name_key,base_key FROM modified_files WHERE document_id=?1",
    )?;
    let prior = names
        .query_map([id], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, String>(1)?,
                r.get::<_, String>(2)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if let Some(target) = output {
        // On a case-insensitive volume two spellings can address one inode.
        // Stage the bytes first, then retire only our other spellings.
        for (old, old_key, _) in &prior {
            if old != &target.name && old_key == &target.key {
                remove(&path(dir, old)?)?;
            }
        }
        if target.replace {
            fs::rename(temp, &target.path)?;
        } else {
            // A file from outside Loom could arrive after the availability
            // check. Give up that reservation and try the next free name.
            use rustix::fs::{renameat_with, RenameFlags, CWD};
            match renameat_with(CWD, temp, CWD, &target.path, RenameFlags::NOREPLACE) {
                Ok(()) => {}
                Err(rustix::io::Errno::EXIST) => {
                    tx.execute(
                        "DELETE FROM pending_file_names WHERE document_id=? AND name=?",
                        params![id, target.name],
                    )?;
                    return Ok(false);
                }
                Err(error) => return Err(error.into()),
            }
        }
        remove(temp)?; // rename may be a no-op on two hard links
        tx.execute(
            "INSERT INTO modified_files(document_id,name,name_key,base_key,revision) VALUES(?,?,?,?,?)
             ON CONFLICT(document_id) DO UPDATE SET name=excluded.name,name_key=excluded.name_key,
                base_key=excluded.base_key,revision=excluded.revision",
            params![id,target.name,target.key,target.base,revision]
        )?;
    }
    for (old, old_key, base) in prior {
        if output.is_some_and(|target| target.key == old_key) {
            continue;
        }
        remove(&path(dir, &old)?)?;
        // If a collision goes away, give the unsuffixed title to the
        // remaining copy. Lower document IDs get the first free slot.
        tx.execute(
            "INSERT INTO pending_files(document_id)
             SELECT document_id FROM modified_files
             WHERE document_id<>?1 AND (base_key=?2 OR base_key=?3) AND name_key<>base_key
             ON CONFLICT(document_id) DO NOTHING",
            params![id, base, old_key],
        )?;
    }
    Ok(true)
}
