//! Fingerprints belong to the currently published revision. Match groups
//! are derived from indexes, so deletion and replacement cannot leave stale
//! pairs behind. Only byte matches short-circuit an upload.
use anyhow::Result;
use pulldown_cmark::{Event, Options, Parser, Tag, TagEnd};
use rusqlite::{params, Connection};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::{fs::File, io, path::Path};

pub fn init(c: &mut Connection) -> Result<()> {
    c.execute_batch(
        "CREATE TABLE IF NOT EXISTS document_fingerprints (
            document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
            file_sha256 BLOB CHECK(length(file_sha256)=32),
            text_sha256 BLOB CHECK(length(text_sha256)=32)
         );
         CREATE INDEX IF NOT EXISTS fingerprint_file ON document_fingerprints(file_sha256);
         CREATE INDEX IF NOT EXISTS fingerprint_text ON document_fingerprints(text_sha256);
         CREATE VIEW IF NOT EXISTS document_matches AS
            SELECT f.document_id, p.document_id AS other_id,
                   CASE WHEN p.file_sha256=f.file_sha256 THEN 'file' ELSE 'text' END AS kind
            FROM document_fingerprints f JOIN document_fingerprints p
              ON (p.file_sha256=f.file_sha256 OR p.text_sha256=f.text_sha256)
              AND p.document_id<>f.document_id;
         CREATE VIEW IF NOT EXISTS duplicate_documents AS
            SELECT document_id FROM document_fingerprints WHERE file_sha256 IN
              (SELECT file_sha256 FROM document_fingerprints WHERE file_sha256 IS NOT NULL
               GROUP BY file_sha256 HAVING count(*)>1)
            UNION
            SELECT document_id FROM document_fingerprints WHERE text_sha256 IN
              (SELECT text_sha256 FROM document_fingerprints WHERE text_sha256 IS NOT NULL
               GROUP BY text_sha256 HAVING count(*)>1);",
    )?;
    // The library lock excludes other Core instances. Checkpoint the initial
    // scan in batches. A missing original remains searchable and is retried
    // on a later start if the user restores it.
    let mut after = 0i64;
    loop {
        let mut query = c.prepare(
            "SELECT id,path FROM documents LEFT JOIN document_fingerprints ON document_id=id
             WHERE id>? AND file_sha256 IS NULL ORDER BY id LIMIT 64",
        )?;
        let rows = query
            .query_map([after], |r| {
                Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        drop(query);
        if rows.is_empty() {
            return Ok(());
        }
        let mut batch = Vec::with_capacity(rows.len());
        for (id, path) in rows {
            after = id;
            let hash = fingerprint(Path::new(&path))
                .map_err(|e| {
                    eprintln!("Could not fingerprint document {id}: {e}");
                })
                .ok();
            batch.push((id, hash));
        }
        let tx = c.transaction()?;
        for (id, hash) in batch {
            set_file(&tx, id, hash.as_ref())?;
            publish_text(&tx, id)?;
        }
        tx.commit()?;
    }
}

pub fn fingerprint(path: &Path) -> io::Result<[u8; 32]> {
    let mut hash = Sha256::new();
    io::copy(&mut File::open(path)?, &mut hash)?;
    Ok(hash.finalize().into())
}

pub fn set_file(c: &Connection, id: i64, hash: Option<&[u8; 32]>) -> Result<()> {
    c.execute(
        "INSERT INTO document_fingerprints(document_id,file_sha256) VALUES(?,?)
         ON CONFLICT(document_id) DO UPDATE SET file_sha256=excluded.file_sha256,text_sha256=NULL",
        params![id, hash],
    )?;
    Ok(())
}

pub fn find(c: &Connection, hash: &[u8; 32]) -> Result<Option<i64>> {
    let mut stmt = c.prepare_cached(
        "SELECT id,path FROM document_fingerprints JOIN documents ON id=document_id
         WHERE file_sha256=?
         ORDER BY CASE status WHEN 'ready' THEN 0 WHEN 'processing' THEN 1 ELSE 2 END,id",
    )?;
    let mut matches = stmt.query([hash])?;
    while let Some(row) = matches.next()? {
        // Imported files can live outside the library. A missing or externally
        // modified source must never cause a user's upload to be discarded.
        if fingerprint(Path::new(row.get_ref(1)?.as_str()?)).is_ok_and(|h| h == *hash) {
            return Ok(Some(row.get(0)?));
        }
    }
    Ok(None)
}

fn text_fingerprint(pages: u32, markdown: &str) -> Option<[u8; 32]> {
    if pages == 0 {
        return None;
    }
    // Hash visible words, punctuation and numbers. Markdown syntax, page
    // markers, image URLs and individual line breaks are scanner-dependent.
    let mut visible = String::new();
    let mut image_depth = 0;
    for event in Parser::new_ext(markdown, Options::ENABLE_TABLES) {
        match event {
            Event::Start(Tag::Image { .. }) => image_depth += 1,
            Event::End(TagEnd::Image) => image_depth -= 1,
            _ if image_depth > 0 => {}
            Event::Text(s) | Event::Code(s) => visible.push_str(&s),
            Event::Html(s) => {
                // OCR can produce raw HTML tables. Preserve cell values.
                for part in s.split('<') {
                    if let Some((_, text)) = part.split_once('>') {
                        visible.push(' ');
                        visible.push_str(text);
                    } else if !s.starts_with('<') {
                        visible.push_str(part);
                    }
                }
            }
            Event::SoftBreak
            | Event::HardBreak
            | Event::Rule
            | Event::End(
                TagEnd::Paragraph
                | TagEnd::Heading(_)
                | TagEnd::TableCell
                | TagEnd::Item
                | TagEnd::CodeBlock,
            ) => visible.push(' '),
            _ => {}
        }
    }
    if visible
        .chars()
        .filter(|c| c.is_alphanumeric())
        .take(64)
        .count()
        < 64
    {
        return None;
    }
    let mut hash = Sha256::new().chain_update(pages.to_be_bytes());
    for word in visible.split_whitespace() {
        hash.update(word.to_lowercase().as_bytes());
        hash.update(b" ");
    }
    Some(hash.finalize().into())
}

pub fn publish_text(c: &Connection, id: i64) -> Result<()> {
    let hash = c.query_row(
        "SELECT coalesce(pages,0),content,status='ready' FROM documents WHERE id=?",
        [id],
        |r| {
            Ok(if r.get::<_, bool>(2)? {
                text_fingerprint(r.get(0)?, r.get_ref(1)?.as_str()?)
            } else {
                None
            })
        },
    )?;
    c.execute(
        "UPDATE document_fingerprints SET text_sha256=? WHERE document_id=?",
        params![hash, id],
    )?;
    Ok(())
}

pub fn matches(c: &Connection, id: i64) -> Result<Value> {
    let mut query = c.prepare_cached(
        "SELECT id,title,date,kind FROM document_matches JOIN documents ON id=other_id
         WHERE document_id=? ORDER BY kind,id",
    )?;
    let matches = query
        .query_map([id], |r| {
            Ok(json!({
                "id":r.get::<_, i64>(0)?, "title":r.get::<_, String>(1)?,
                "date":r.get::<_, String>(2)?, "kind":r.get::<_, String>(3)?
            }))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    Ok(Value::Array(matches))
}
