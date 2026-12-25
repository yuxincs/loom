-- During a rebuild, continue searching the old passages for each document
-- until its replacement set is complete. Both sets cascade on deletion.
CREATE TABLE previous_chunks (
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL,
    text TEXT NOT NULL,
    context TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL,
    vector BLOB NOT NULL,
    PRIMARY KEY(document_id, ordinal)
);
CREATE INDEX pending_by_document ON document_chunks(document_id) WHERE vector IS NULL;

CREATE VIEW searchable_chunks AS
    SELECT document_id, ordinal, text, model, vector
    FROM previous_chunks
    UNION ALL
    SELECT document_id, ordinal, text, model, vector
    FROM document_chunks c
    WHERE vector IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM previous_chunks p
        WHERE p.document_id = c.document_id AND p.model = c.model
    );
