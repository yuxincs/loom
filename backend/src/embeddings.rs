//! Keep vectors bound to both the model revision and the exact passage input.
use crate::inference::Client;
use anyhow::{ensure, Result};
use rusqlite::{params, Connection, OptionalExtension, Transaction};
use serde::Deserialize;

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
pub struct Model {
    pub model_id: String,
    pub dimensions: usize,
}

impl Model {
    pub async fn discover(client: &Client) -> Result<Self> {
        let model = client.legacy_model().await?;
        ensure!(
            !model.model_id.trim().is_empty()
                && model.dimensions > 0
                && model
                    .dimensions
                    .checked_mul(4)
                    .and_then(|n| i64::try_from(n).ok())
                    .is_some(),
            "Invalid embedding model identity"
        );
        Ok(model)
    }

    pub fn matches(&self, id: &str, bytes: &[u8]) -> bool {
        self.model_id == id && bytes.len() == self.dimensions * 4
    }

    // A provider can be unreachable or incorrectly configured. Keep each old
    // vector under its real identity until its replacement passes validation.
    // Reverting the configuration drops jobs for vectors that match again.
    pub fn reconcile(&self, tx: &Transaction) -> Result<()> {
        tx.execute("DELETE FROM embedding_replacements", [])?;
        tx.execute(
            "INSERT INTO embedding_replacements(ordinal,document_id)
             SELECT ordinal,document_id FROM document_chunks
             WHERE vector IS NOT NULL AND (model<>?1 OR length(vector)<>?2)",
            params![self.model_id, self.dimensions * 4],
        )?;
        Ok(())
    }

    // The short suffix keeps the indexes small. Equality of the entire model
    // and input is always checked, including any heading or table context.
    pub fn cached(&self, c: &Connection, input: &str) -> Result<Option<Vec<u8>>> {
        Ok(c.query_row(
            "SELECT vector FROM document_chunks
               WHERE vector IS NOT NULL AND substr(context||text,-64)=substr(?1,-64)
                 AND context||text=?1 AND model=?2 AND length(vector)=?3
             UNION ALL
             SELECT vector FROM previous_chunks
               WHERE substr(context||text,-64)=substr(?1,-64)
                 AND context||text=?1 AND model=?2 AND length(vector)=?3
             LIMIT 1",
            params![input, self.model_id, self.dimensions * 4],
            |r| r.get(0),
        )
        .optional()?)
    }
}

pub fn init(c: &Connection) -> Result<()> {
    // No cache table: deleting the last owning document removes its vectors.
    c.execute_batch(
        "CREATE INDEX IF NOT EXISTS chunk_input ON document_chunks(substr(context||text,-64))
            WHERE vector IS NOT NULL;
         CREATE INDEX IF NOT EXISTS prior_input ON previous_chunks(substr(context||text,-64));
         CREATE TABLE IF NOT EXISTS embedding_replacements (
              ordinal INTEGER NOT NULL,
              document_id INTEGER NOT NULL,
              PRIMARY KEY(ordinal, document_id),
              FOREIGN KEY(document_id,ordinal) REFERENCES document_chunks(document_id,ordinal)
                  ON DELETE CASCADE
         ) WITHOUT ROWID;
         CREATE INDEX IF NOT EXISTS replacements_by_document ON embedding_replacements(document_id);
         CREATE TRIGGER IF NOT EXISTS finish_replacement
             AFTER UPDATE OF model,vector ON document_chunks WHEN OLD.vector IS NOT NULL
         BEGIN
             DELETE FROM embedding_replacements
              WHERE ordinal=OLD.ordinal AND document_id=OLD.document_id;
         END;
         CREATE VIEW IF NOT EXISTS pending_embeddings AS
            SELECT ordinal,document_id FROM document_chunks WHERE vector IS NULL
            UNION ALL SELECT ordinal,document_id FROM embedding_replacements;",
    )?;
    Ok(())
}

pub struct Job {
    pub id: i64,
    pub ordinal: i64,
    pub input: String,
    pub cached: Option<Vec<u8>>,
}

pub fn next(c: &Connection, model: &Model, after: (i64, i64)) -> Result<Option<Job>> {
    let mut job = c
        .query_row(
            "SELECT ordinal,document_id,context||text FROM document_chunks
            WHERE (ordinal,document_id)=(
              SELECT ordinal,document_id FROM pending_embeddings
              WHERE (ordinal,document_id)>(?1,?2)
              ORDER BY ordinal,document_id LIMIT 1)",
            params![after.0, after.1],
            |r| {
                Ok(Job {
                    ordinal: r.get(0)?,
                    id: r.get(1)?,
                    input: r.get(2)?,
                    cached: None,
                })
            },
        )
        .optional()?;
    if let Some(j) = &mut job {
        j.cached = model.cached(c, &j.input)?;
    }
    Ok(job)
}
