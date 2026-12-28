CREATE TABLE IF NOT EXISTS upload_receipts (
    device_id INTEGER NOT NULL,
    key_hash BLOB NOT NULL CHECK(length(key_hash)=32),
    payload_hash BLOB NOT NULL CHECK(length(payload_hash)=32),
    document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    duplicate INTEGER NOT NULL DEFAULT 0 CHECK(duplicate IN (0,1)),
    PRIMARY KEY(device_id,key_hash)
 ) WITHOUT ROWID;
 CREATE TABLE IF NOT EXISTS pending_uploads (name TEXT PRIMARY KEY NOT NULL);
 CREATE TABLE IF NOT EXISTS edited_documents (
    document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
    original_path TEXT NOT NULL UNIQUE
 );
