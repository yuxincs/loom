-- Only a server-defined alias and a fingerprint of its destination are durable.
-- Reusing an alias for another URL must never redirect existing deliveries.
CREATE TABLE IF NOT EXISTS workflows (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL COLLATE NOCASE UNIQUE CHECK (length(name) BETWEEN 1 AND 100),
    trigger_kind TEXT NOT NULL,
    action_kind TEXT NOT NULL,
    target TEXT NOT NULL,
    target_hash BLOB NOT NULL CHECK (length(target_hash) = 32),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    available INTEGER NOT NULL CHECK (available IN (0, 1)),
    last_delivered_at TEXT,
    UNIQUE (trigger_kind, action_kind, target)
);

-- A delivery's ID and body stay fixed across retries and process restarts.
-- NULL retry_at means automatic attempts have stopped. Success removes the row.
CREATE TABLE IF NOT EXISTS workflow_deliveries (
    id TEXT PRIMARY KEY NOT NULL,
    workflow_id INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    payload BLOB NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    retry_at INTEGER,
    UNIQUE (workflow_id, document_id)
);
CREATE INDEX IF NOT EXISTS delivery_document ON workflow_deliveries(document_id);
CREATE INDEX IF NOT EXISTS delivery_due ON workflow_deliveries(retry_at) WHERE retry_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS delivery_workflow ON workflow_deliveries(workflow_id, retry_at);
