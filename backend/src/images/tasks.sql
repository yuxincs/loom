-- A task covers a possible file without an owner. It survives cancellation
-- of the document or refresh. A retry only needs the hash and current links.
CREATE TABLE IF NOT EXISTS pending_image_tasks (
    sha256 TEXT PRIMARY KEY NOT NULL
        CHECK (length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*')
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS image_by_hash ON document_images(sha256)
    WHERE sha256 IS NOT NULL;

-- A normal checkpoint and a legacy geometry backfill both acknowledge the
-- file in the same transaction that makes the reference durable.
CREATE TRIGGER IF NOT EXISTS image_attached AFTER INSERT ON document_images
WHEN NEW.sha256 IS NOT NULL BEGIN
    DELETE FROM pending_image_tasks WHERE sha256=NEW.sha256;
END;
CREATE TRIGGER IF NOT EXISTS image_backfilled AFTER UPDATE OF sha256 ON document_images
WHEN NEW.sha256 IS NOT NULL BEGIN
    DELETE FROM pending_image_tasks WHERE sha256=NEW.sha256;
END;

-- Count both staged and published references, including rows removed by
-- ON DELETE CASCADE. A replacement gets a new row and a new image ID.
CREATE TRIGGER IF NOT EXISTS image_hash_immutable BEFORE UPDATE OF sha256 ON document_images
WHEN OLD.sha256 IS NOT NULL AND OLD.sha256 IS NOT NEW.sha256 BEGIN
    SELECT RAISE(ABORT, 'Cannot change an attached image hash');
END;
CREATE TRIGGER IF NOT EXISTS image_released AFTER DELETE ON document_images
WHEN OLD.sha256 IS NOT NULL
AND NOT EXISTS (SELECT 1 FROM document_images WHERE sha256=OLD.sha256) BEGIN
    INSERT INTO pending_image_tasks(sha256) VALUES(OLD.sha256) ON CONFLICT DO NOTHING;
END;
