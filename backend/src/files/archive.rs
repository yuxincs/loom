//! Adopt external originals one at a time under the startup library lock.
//! A crash leaves either a pending upload or a fully published archive.
use crate::upload;
use anyhow::{ensure, Context, Result};
use rusqlite::{params, Connection, TransactionBehavior};
use rustix::fs::{open, openat, Mode, OFlags};
use rustix::io::Errno;
use std::{fs::File, io, os::unix::fs::MetadataExt, path::Path};
use uuid::Uuid;

struct Source {
    id: i64,
    path: String,
    mime: String,
    edited: bool,
}

pub(super) fn adopt(c: &mut Connection, dir: &Path) -> Result<()> {
    let originals = dir.join("originals");
    let revisions = dir.join("revisions");
    let archive = File::from(open(
        &originals,
        OFlags::RDONLY | OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC,
        Mode::empty(),
    )?);
    let mut after = 0i64;
    loop {
        let mut query = c.prepare_cached(
            "SELECT d.id,coalesce(e.original_path,d.path),d.mime,e.document_id IS NOT NULL
             FROM documents d LEFT JOIN edited_documents e ON e.document_id=d.id
             WHERE d.id>? ORDER BY d.id LIMIT 256",
        )?;
        let batch = query
            .query_map([after], |row| {
                Ok(Source {
                    id: row.get(0)?,
                    path: row.get(1)?,
                    mime: row.get(2)?,
                    edited: row.get(3)?,
                })
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        drop(query);
        if batch.is_empty() {
            return Ok(());
        }
        for source in batch {
            after = source.id;
            let parent = Path::new(&source.path).parent();
            if source.path.is_empty() || parent == Some(&revisions) {
                continue;
            }
            let owned = parent == Some(&originals);
            if owned && upload::managed_name(dir, Path::new(&source.path)).is_none() {
                continue;
            }
            source
                .archive(c, dir, &archive, owned)
                .with_context(|| format!("Archiving original for document {}", source.id))?;
        }
    }
}

impl Source {
    fn remember(&self, c: &Connection) -> Result<()> {
        c.execute(
            "INSERT INTO imported_documents(source_path,document_id) VALUES(?,?)
             ON CONFLICT(source_path) DO NOTHING",
            params![self.path, self.id],
        )?;
        Ok(())
    }

    fn archive(&self, c: &mut Connection, dir: &Path, archive: &File, owned: bool) -> Result<()> {
        let flags = OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC;
        let mut input = match open(&self.path, flags, Mode::empty()) {
            Ok(fd) => File::from(fd),
            Err(Errno::NOENT | Errno::NOTDIR | Errno::ACCESS | Errno::PERM | Errno::LOOP) => {
                // Keep the path for a later retry and retain the import identity
                // if the user deletes this document while the source is offline.
                eprintln!("Original unavailable for document {}", self.id);
                return if owned { Ok(()) } else { self.remember(c) };
            }
            Err(e) => return Err(e.into()),
        };
        let before = input.metadata()?;
        ensure!(before.is_file(), "Expected a regular original");
        if owned {
            // Upgrade only Loom's own regular files. Never change the mode
            // of an external import or a shared inode.
            let mut permissions = before.permissions();
            if before.nlink() == 1 && !permissions.readonly() {
                permissions.set_readonly(true);
                input.set_permissions(permissions)?;
            }
            return Ok(());
        }
        let name = format!("{}.{}", Uuid::new_v4(), super::suffix(&self.mime));
        let path = dir.join("originals").join(&name);
        ensure!(!path.try_exists()?, "Archive name already in use");
        c.execute("INSERT INTO pending_uploads(name) VALUES(?)", [&name])?;
        let mut output = match openat(
            archive,
            &name,
            OFlags::WRONLY | OFlags::CREATE | OFlags::EXCL | OFlags::CLOEXEC,
            Mode::RUSR,
        ) {
            Ok(fd) => File::from(fd),
            Err(e) => {
                // Exclusive creation failed, so we never owned this path.
                c.execute("DELETE FROM pending_uploads WHERE name=?", [&name])?;
                return Err(e.into());
            }
        };
        let result = (|| -> Result<()> {
            let copied = io::copy(&mut input, &mut output)?;
            let after = input.metadata()?;
            ensure!(
                copied == before.len()
                    && copied == after.len()
                    && before.modified()? == after.modified()?,
                "Original changed during import"
            );
            output.sync_all()?;
            drop(output);
            archive.sync_all()?;

            let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
            let update = if self.edited {
                "UPDATE edited_documents SET original_path=? WHERE document_id=? AND original_path=?"
            } else {
                "UPDATE documents SET path=? WHERE id=? AND path=?
                 AND NOT EXISTS (SELECT 1 FROM edited_documents WHERE document_id=documents.id)"
            };
            let managed = path.to_str().context("Archive path is not UTF-8")?;
            ensure!(tx.execute(update, params![managed, self.id, self.path])? == 1);
            self.remember(&tx)?;
            ensure!(tx.execute("DELETE FROM pending_uploads WHERE name=?", [&name])? == 1);
            tx.commit()?;
            Ok(())
        })();
        if result.is_err() {
            upload::discard(c, dir, &name)?;
        }
        result
    }
}
