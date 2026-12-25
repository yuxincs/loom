CREATE TABLE documents (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    title TEXT NOT NULL,
    date TEXT NOT NULL DEFAULT (date('now')),
    pages INTEGER,
    mime TEXT NOT NULL,
    path TEXT NOT NULL UNIQUE,
    content TEXT NOT NULL DEFAULT '',
    tags TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'processing'
);

CREATE TABLE document_chunks (
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK(ordinal >= 0),
    start_char INTEGER NOT NULL CHECK(start_char >= 0),
    end_char INTEGER NOT NULL CHECK(end_char > start_char),
    text TEXT NOT NULL,
    context TEXT NOT NULL DEFAULT '',
    model TEXT,
    vector BLOB,
    PRIMARY KEY(document_id, ordinal),
    CHECK ((model IS NULL) = (vector IS NULL))
);

CREATE INDEX pending_chunks ON document_chunks(ordinal,document_id) WHERE vector IS NULL;
CREATE INDEX chunk_model ON document_chunks(model,document_id) WHERE vector IS NOT NULL;
