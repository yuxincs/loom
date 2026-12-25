-- A refresh is staged separately so errors never replace the current OCR text.
CREATE TABLE IF NOT EXISTS ocr_refresh (
    document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'staged', 'applied', 'failed')),
    markdown TEXT,
    pages INTEGER,
    ocr_ms REAL,
    metadata_ms REAL,
    error TEXT,
    CHECK ((state='staged') = (markdown IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS refresh_state ON ocr_refresh(state,document_id);

-- An image ID never changes owners, even when OCR is replaced. A non-null
-- stage_page is the zero-based start of a private, checkpointed PDF section
-- (zero for a single image). Only the active rows appear in the reader.
CREATE TABLE IF NOT EXISTS document_images (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    stage_page INTEGER CHECK(stage_page >= 0),
    src TEXT NOT NULL CHECK(length(src) BETWEEN 1 AND 256),
    geometry TEXT NOT NULL CHECK(json_valid(geometry))
);
CREATE INDEX IF NOT EXISTS document_image_owner ON document_images(document_id,stage_page);

-- Each staged PDF section survives worker restarts.
CREATE TABLE IF NOT EXISTS ocr_refresh_parts (
    document_id INTEGER NOT NULL REFERENCES ocr_refresh(document_id) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    source_sha256 BLOB NOT NULL,
    ocr_model TEXT,
    start_page INTEGER NOT NULL CHECK(start_page >= 0),
    end_page INTEGER NOT NULL CHECK(end_page > start_page),
    markdown TEXT NOT NULL CHECK(length(markdown) > 0),
    ocr_ms REAL NOT NULL CHECK(ocr_ms >= 0),
    metadata_ms REAL NOT NULL CHECK(metadata_ms >= 0),
    PRIMARY KEY(document_id, start_page)
) WITHOUT ROWID;
