CREATE TABLE IF NOT EXISTS imported_documents (
    source_path TEXT PRIMARY KEY NOT NULL,
    document_id INTEGER UNIQUE REFERENCES documents(id) ON DELETE SET NULL
);
CREATE TABLE IF NOT EXISTS pending_files (
    document_id INTEGER PRIMARY KEY,
    retired_path TEXT,
    retired_original TEXT
);
CREATE TABLE IF NOT EXISTS modified_files (
    document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    name_key TEXT NOT NULL UNIQUE,
    base_key TEXT NOT NULL,
    revision TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS modified_base ON modified_files(base_key);
-- A pending name can survive a document deletion. It is released only
-- once the directory change is durable and the job is acknowledged.
CREATE TABLE IF NOT EXISTS pending_file_names (
    document_id INTEGER NOT NULL REFERENCES pending_files(document_id) ON DELETE CASCADE,
    name TEXT PRIMARY KEY NOT NULL,
    name_key TEXT NOT NULL,
    base_key TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS pending_file_owner ON pending_file_names(document_id);
CREATE INDEX IF NOT EXISTS pending_file_key ON pending_file_names(name_key);

CREATE TRIGGER IF NOT EXISTS files_add AFTER INSERT ON documents BEGIN
    INSERT INTO pending_files(document_id) VALUES(NEW.id);
END;
CREATE TRIGGER IF NOT EXISTS files_change
AFTER UPDATE OF path,mime,page_corrections,title,status ON documents
WHEN OLD.path IS NOT NEW.path OR OLD.mime IS NOT NEW.mime
 OR OLD.page_corrections IS NOT NEW.page_corrections OR OLD.title IS NOT NEW.title
 OR (NEW.title='' AND OLD.status IS NOT NEW.status) BEGIN
    INSERT INTO pending_files(document_id) VALUES(NEW.id)
    ON CONFLICT(document_id) DO NOTHING;
END;
CREATE TRIGGER IF NOT EXISTS files_delete BEFORE DELETE ON documents BEGIN
    INSERT INTO pending_files(document_id,retired_path,retired_original)
    VALUES(OLD.id,OLD.path,(SELECT original_path FROM edited_documents WHERE document_id=OLD.id))
    ON CONFLICT(document_id) DO UPDATE SET
        retired_path=excluded.retired_path,retired_original=excluded.retired_original;
    INSERT INTO pending_file_names(document_id,name,name_key,base_key)
    SELECT document_id,name,name_key,base_key FROM modified_files WHERE document_id=OLD.id
    ON CONFLICT(name) DO NOTHING;
END;
