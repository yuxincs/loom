CREATE INDEX IF NOT EXISTS chunk_input ON document_chunks(substr(context||text,-64))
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
    UNION ALL SELECT ordinal,document_id FROM embedding_replacements;
