//! Source offsets count Unicode scalar values in "title\ncontent", end exclusive.
mod markdown;
mod tables;

use crate::embeddings::Model;
use anyhow::{ensure, Result};
use rusqlite::{params, Connection, OptionalExtension, Transaction, TransactionBehavior};
use std::collections::HashMap;

const LIMIT: usize = 1500;
const OVERLAP: usize = 150;
const VERSION: i64 = 6;

pub fn migrate(c: &mut Connection) -> Result<()> {
    c.execute_batch("PRAGMA foreign_keys=ON; PRAGMA journal_mode=WAL;")?;
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let version: i64 = tx.query_row("PRAGMA user_version", [], |r| r.get(0))?;
    ensure!(
        version <= VERSION,
        "Unsupported Loom database version {version}"
    );
    if version == VERSION {
        return Ok(());
    }
    if version < 5 {
        migrate_documents(&tx, version)?;
    }
    tx.execute_batch(include_str!("ranking/fts.sql"))?;
    tx.pragma_update(None, "user_version", VERSION)?;
    tx.commit()?;
    Ok(())
}

fn migrate_documents(tx: &Transaction<'_>, version: i64) -> Result<()> {
    // Existing libraries retain their document IDs, passages, and vectors.
    // Version zero instead copies the retained columns into the new schema.
    if version > 0 {
        for column in ["kind", "correspondent"] {
            if tx
                .prepare("SELECT 1 FROM pragma_table_info('documents') WHERE name=?")?
                .exists([column])?
            {
                tx.execute_batch(&format!("ALTER TABLE documents DROP COLUMN {column}"))?;
            }
        }
    }
    if version == 2 {
        tx.execute_batch(
            "ALTER TABLE previous_chunks ADD COLUMN context TEXT NOT NULL DEFAULT ''",
        )?;
    }
    if version >= 2 {
        return Ok(());
    }
    let existing = tx.table_exists(None, "documents")?;
    if version == 0 {
        if existing {
            tx.execute_batch("ALTER TABLE documents RENAME TO legacy_documents")?;
        }
        tx.execute_batch(include_str!("schema.sql"))?;
    } else {
        tx.execute_batch(
            "ALTER TABLE document_chunks ADD COLUMN context TEXT NOT NULL DEFAULT ''",
        )?;
    }
    tx.execute_batch(include_str!("upgrade.sql"))?;
    if version == 0 && existing {
        tx.execute_batch("INSERT INTO documents(id,title,date,pages,mime,path,content,tags,status)
            SELECT id,title,date,pages,mime,path,content,tags,status FROM legacy_documents;
            INSERT INTO previous_chunks(document_id,ordinal,text,model,vector)
            SELECT id,0,substr(title || char(10) || content,1,1500),model,vector FROM legacy_documents
            WHERE status='ready' AND vector IS NOT NULL AND model IS NOT NULL
                AND instr(title || content,char(0))=0;
            DROP TABLE legacy_documents;")?;
    } else if version == 1 {
        tx.execute_batch("INSERT INTO previous_chunks(document_id,ordinal,text,model,vector)
            SELECT document_id,ordinal,text,model,vector FROM document_chunks WHERE vector IS NOT NULL;
            DELETE FROM document_chunks;")?;
    }
    {
        let mut stmt = tx.prepare("SELECT id FROM documents WHERE status='ready'")?;
        for id in stmt.query_map([], |r| r.get(0))? {
            index_document(tx, id?)?;
        }
    }
    Ok(())
}

pub fn index_document(tx: &Transaction, id: i64) -> Result<()> {
    // Initial import/migration can run offline. The worker verifies the
    // migrated model against the current AI configuration before indexing.
    replace_passages(tx, id, None)
}

pub fn replace_passages(tx: &Transaction, id: i64, model: Option<&Model>) -> Result<()> {
    let doc = tx
        .query_row(
            "SELECT title,content FROM documents WHERE id=?",
            [id],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, String>(1)?)),
        )
        .optional()?;
    let Some((title, body)) = doc else {
        return Ok(());
    };
    // Another OCR result can supersede an unfinished rebuild. Reuse ready
    // vectors from either generation, even when passages move to new ordinals.
    let mut previous = HashMap::new();
    {
        let mut st = tx.prepare_cached(
            "SELECT context||text,model,vector FROM previous_chunks WHERE document_id=?1
             UNION ALL
             SELECT context||text,model,vector FROM document_chunks
                 WHERE document_id=?1 AND vector IS NOT NULL",
        )?;
        let mut rows = st.query([id])?;
        while let Some(row) = rows.next()? {
            let input = row.get::<_, String>(0)?;
            let source = row.get::<_, String>(1)?;
            let bytes = row.get::<_, Vec<u8>>(2)?;
            if model.is_none_or(|m| m.matches(&source, &bytes)) {
                previous.insert(input, (source, bytes));
            }
        }
    }
    // The old inputs are captured before moving any passage. Update changed
    // slots only, so an edit near the end leaves the untouched prefix alone.
    let chars: Vec<_> = title.chars().chain(['\n']).chain(body.chars()).collect();
    let mut insert = tx.prepare_cached(
        "INSERT INTO document_chunks(document_id,ordinal,start_char,end_char,text,context,model,vector)
         VALUES(?,?,?,?,?,?,?,?)
         ON CONFLICT(document_id, ordinal) DO UPDATE SET
           start_char=excluded.start_char,end_char=excluded.end_char,
           text=excluded.text,context=excluded.context,model=excluded.model,vector=excluded.vector
         WHERE (start_char,end_char,text,context,model,vector) IS NOT
               (excluded.start_char,excluded.end_char,excluded.text,excluded.context,excluded.model,excluded.vector)",
    )?;
    let mut ordinal = 0;
    for passage in markdown::passages(&title, &body, &chars) {
        let span = passage.span;
        let text: String = chars[span.clone()].iter().collect();
        if text.trim().is_empty() {
            continue;
        }
        ensure!(
            span.len() + passage.context.chars().count() <= LIMIT,
            "Passage exceeds embedding limit"
        );
        let input = format!("{}{text}", passage.context);
        // Merged documents start with a new ID. Copy an exact, compatible
        // vector from any source before publication, even if a source is
        // deleted immediately afterwards. Never reuse on text alone.
        let local = previous.get(&input);
        let shared = match (local, model) {
            (None, Some(m)) => m.cached(tx, &input)?.map(|v| (m.model_id.clone(), v)),
            _ => None,
        };
        let cached = local.or(shared.as_ref());
        insert.execute(params![
            id,
            ordinal,
            span.start,
            span.end,
            text,
            passage.context,
            cached.map(|(source, _)| source),
            cached.map(|(_, bytes)| bytes)
        ])?;
        ordinal += 1;
    }
    tx.execute(
        "DELETE FROM document_chunks WHERE document_id=? AND ordinal>=?",
        params![id, ordinal],
    )?;
    finish_if_ready(tx, id)
}

fn finish_if_ready(tx: &Transaction, id: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM previous_chunks WHERE document_id=?1 AND NOT EXISTS
        (SELECT 1 FROM document_chunks WHERE document_id=?1 AND vector IS NULL)",
        [id],
    )?;
    Ok(())
}

pub fn store_embedding(
    tx: &Transaction,
    id: i64,
    ordinal: i64,
    input: &str,
    model: &str,
    vector: &[u8],
) -> Result<()> {
    // A late result must never land on a deleted or replaced passage.
    let mut updated = tx.execute(
        "UPDATE document_chunks SET model=?,vector=?
        WHERE document_id=? AND ordinal=? AND context||text=?
          AND (vector IS NULL OR (ordinal,document_id) IN embedding_replacements)",
        params![model, vector, id, ordinal, input],
    )?;
    if updated == 0 {
        // A page reorder can move an in-flight input to another ordinal.
        // Keep the completed work only if the full input still exists.
        updated = tx.execute(
            "UPDATE document_chunks SET model=?,vector=?
             WHERE document_id=? AND context||text=?
               AND (vector IS NULL OR (ordinal,document_id) IN embedding_replacements)",
            params![model, vector, id, input],
        )?;
    }
    if updated > 0 {
        finish_if_ready(tx, id)?;
    }
    Ok(())
}

pub fn remove(c: &mut Connection, id: i64) -> Result<bool> {
    // Preparing the FTS delete trigger can open a read snapshot. Acquire the
    // writer first so a concurrent search metric cannot block the upgrade.
    let tx = c.transaction_with_behavior(TransactionBehavior::Immediate)?;
    // ON DELETE CASCADE runs in this transaction, including unembedded chunks.
    let deleted = tx.execute("DELETE FROM documents WHERE id=?", [id])?;
    tx.commit()?;
    Ok(deleted == 1)
}
