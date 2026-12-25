//! One-time import of MiniCPM's legacy recovery export. No text or passage
//! changes. Each document is a separate, restartable checkpoint.
use super::{store, Geometry};
use anyhow::{ensure, Context, Result};
use rusqlite::{params, Connection, TransactionBehavior};
use rustix::fs::{open, openat, Mode, OFlags};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, HashSet},
    fs::File,
    io::{BufRead, BufReader, Read},
    path::{Component, Path, PathBuf},
};

#[derive(Deserialize)]
struct Document {
    id: i64,
    path: PathBuf,
    digest: String,
    pages: BTreeMap<u32, Vec<Entry>>,
}

#[derive(Deserialize)]
struct Entry {
    index: usize,
    image_id: Option<i64>,
    #[serde(rename = "ref")]
    src: String,
}

#[derive(Deserialize)]
struct Descriptor {
    sha256: String,
    bytes: u64,
    #[serde(flatten)]
    geometry: Geometry,
}

fn flags() -> OFlags {
    OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC
}

// Never open paths from Markdown. All export filenames come from integers.
// Original paths are relative, and no component may be a symlink.
fn regular_file(parent: &File, path: &Path) -> Result<File> {
    let mut file = parent.try_clone()?;
    for component in path.components() {
        let Component::Normal(name) = component else {
            anyhow::bail!("Unsafe recovery path");
        };
        file = openat(&file, name, flags(), Mode::empty())?.into();
    }
    ensure!(file.metadata()?.is_file(), "Expected regular file");
    Ok(file)
}

fn normalize(mut g: Geometry) -> Result<Geometry> {
    let [x, y, u, v] = g.bbox.map(|n| n as i32);
    if g.polygon
        .as_deref()
        .is_some_and(|p| p.is_empty() || p == [[x, y], [u, y], [u, v], [x, v]])
    {
        g.polygon = None;
    }
    ensure!(g.valid(), "Invalid recovered geometry");
    Ok(g)
}

fn descriptors(doc: &Document, dir: &File) -> Result<Vec<Descriptor>> {
    let mut result = Vec::new();
    let mut sizes = BTreeMap::new();
    for (&page, entries) in &doc.pages {
        for entry in entries {
            ensure!(entry.index == result.len(), "Invalid image order");
            let file = regular_file(dir, Path::new(&format!("{}.json", entry.index)))?;
            let mut d: Descriptor = serde_json::from_reader(BufReader::new(file))?;
            d.geometry = normalize(d.geometry)?;
            ensure!(
                d.geometry.page == page
                    && store::valid_hash(&d.sha256)
                    && d.bytes >= 45
                    && *sizes.entry(d.sha256.clone()).or_insert(d.bytes) == d.bytes,
                "Invalid PNG descriptor"
            );
            // SDK names use rounded bounds. The actual crop truncates them.
            let name = entry
                .src
                .strip_suffix(".png")
                .context("Invalid image name")?;
            let (prefix, bounds) = name.split_once("_box_").context("Missing bounds")?;
            let mut values = bounds.split('_');
            ensure!(
                entry.src.len() <= 256
                    && prefix.starts_with("imgs/input")
                    && prefix.contains("_img_in_")
                    && prefix
                        .bytes()
                        .all(|n| n.is_ascii_alphanumeric() || matches!(n, b'/' | b'_'))
                    && d.geometry.bbox.iter().all(|&n| values
                        .next()
                        .and_then(|s| s.parse::<u32>().ok())
                        .is_some_and(|v| v.abs_diff(n) <= 1))
                    && values.next().is_none(),
                "Invalid image reference"
            );
            result.push(d);
        }
    }
    ensure!(!result.is_empty(), "Empty image plan");
    Ok(result)
}

// Existing IDs in plan order, along with whether each still needs a hash.
fn verify(
    c: &Connection,
    original: &Path,
    doc: &Document,
    files: &[Descriptor],
) -> Result<Vec<(i64, bool)>> {
    let (path, text, pages): (String, String, Option<u32>) = c.query_row(
        "SELECT d.path,d.content,r.pages FROM documents d JOIN ocr_refresh r ON r.document_id=d.id
         WHERE d.id=? AND d.status='ready' AND r.state='applied'",
        [doc.id],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
    )?;
    // Legacy recovery plans name the export's external path. It still
    // identifies an archived original, but never a reordered or edited PDF.
    let same_source = Path::new(&path) == original
        || (c.table_exists(None, "imported_documents")?
            && c.prepare_cached(
                "SELECT 1 FROM imported_documents i WHERE i.document_id=? AND i.source_path=?
                 AND NOT EXISTS (SELECT 1 FROM edited_documents WHERE document_id=i.document_id)",
            )?
            .exists(params![doc.id, original.to_str().context("Original path")?])?);
    ensure!(
        same_source
            && format!("{:x}", Sha256::digest(text.as_bytes())) == doc.digest
            && pages.is_none_or(|n| doc.pages.keys().all(|&p| p <= n)),
        "Original or OCR no longer matches plan"
    );
    let mut sources = text
        .match_indices("imgs/input")
        .map(|(i, _)| &text[i..])
        .filter(|s| s.starts_with("imgs/input/") || s.starts_with("imgs/input_page_"));
    let mut stmt = c.prepare(
        "SELECT id,stage_page,src,geometry,sha256 FROM document_images WHERE document_id=? ORDER BY id"
    )?;
    let mut rows = stmt.query([doc.id])?;
    let mut existing = Vec::new();
    for e in doc.pages.values().flatten() {
        ensure!(
            sources.next().is_some_and(|s| s.starts_with(&e.src)),
            "Changed image source"
        );
        let Some(row) = rows.next()? else {
            ensure!(
                existing.is_empty() && e.image_id.is_none(),
                "Missing planned image"
            );
            continue;
        };
        let file = &files[e.index];
        let id: i64 = row.get(0)?;
        let hash: Option<String> = row.get(4)?;
        let geometry = normalize(serde_json::from_str(row.get_ref(3)?.as_str()?)?)?;
        ensure!(
            row.get::<_, Option<i64>>(1)?.is_none()
                && row.get_ref(2)?.as_str()? == e.src
                && geometry == file.geometry
                && hash.as_ref().is_none_or(|h| *h == file.sha256)
                && e.image_id.map_or(hash.is_some(), |planned| planned == id),
            "Changed or staged image"
        );
        existing.push((id, hash.is_none()));
    }
    ensure!(
        sources.next().is_none() && rows.next()?.is_none(),
        "Unexpected extra image"
    );
    Ok(existing)
}

fn import_document(
    root: &Path,
    c: &mut Connection,
    originals: &Path,
    crops: &File,
    doc: &Document,
) -> Result<usize> {
    let dir = File::from(openat(
        crops,
        doc.id.to_string(),
        flags() | OFlags::DIRECTORY,
        Mode::empty(),
    )?);
    let files = descriptors(doc, &dir)?;
    let original = originals.join(&doc.path);
    verify(c, &original, doc, &files)?;
    let originals = File::from(open(originals, flags() | OFlags::DIRECTORY, Mode::empty())?);
    regular_file(&originals, &doc.path)?;

    let batch = store::Batch::reserve(c, root, files.iter().map(|f| f.sha256.clone()).collect())?;
    for (index, d) in files.iter().enumerate() {
        let mut file = regular_file(&dir, Path::new(&format!("{index}.png")))?;
        ensure!(file.metadata()?.len() == d.bytes, "Incorrect PNG size");
        let mut png = Vec::new();
        file.read_to_end(&mut png)?;
        let [x, y, u, v] = d.geometry.bbox;
        ensure!(
            png.len() as u64 == d.bytes
                && png[16..20] == (u - x).to_be_bytes()
                && png[20..24] == (v - y).to_be_bytes(),
            "PNG dimensions or size differ"
        );
        batch.put(c, &d.sha256, &png)?;
    }

    // Recheck ownership while holding all hash locks. Both insert and update
    // acknowledge reservations via SQLite triggers, including identical retries.
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let existing = verify(&tx, &original, doc, &files)?;
    for e in doc.pages.values().flatten() {
        let d = &files[e.index];
        if let Some(&(id, _)) = existing.get(e.index) {
            ensure!(
                tx.execute(
                    "UPDATE document_images SET sha256=? WHERE id=? AND document_id=?",
                    params![d.sha256, id, doc.id]
                )? == 1
            );
        } else {
            tx.execute(
                "INSERT INTO document_images(document_id,src,geometry,sha256) VALUES(?,?,?,?)",
                params![doc.id, e.src, serde_json::to_string(&d.geometry)?, d.sha256],
            )?;
        }
    }
    tx.commit()?;
    Ok(if existing.is_empty() {
        files.len()
    } else {
        existing.iter().filter(|r| r.1).count()
    })
}

pub fn attach(
    root: &Path,
    c: &mut Connection,
    originals: &Path,
    plan: &Path,
    crops: &Path,
) -> Result<()> {
    let originals = originals.canonicalize()?;
    let crops = File::from(open(crops, flags() | OFlags::DIRECTORY, Mode::empty())?);
    let plan = File::from(open(plan, flags(), Mode::empty())?);
    ensure!(plan.metadata()?.is_file(), "Expected a regular plan file");
    let mut docs = HashSet::new();
    let mut added = 0;
    for line in BufReader::new(plan).lines() {
        let doc: Document = serde_json::from_str(&line?)?;
        ensure!(
            doc.id > 0 && docs.insert(doc.id),
            "Invalid or duplicate document ID"
        );
        added += import_document(root, c, &originals, &crops, &doc)
            .with_context(|| format!("Image import for document {}", doc.id))?;
    }
    println!(
        "Verified {} documents and attached {added} images.",
        docs.len()
    );
    Ok(())
}
