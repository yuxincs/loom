CREATE TABLE IF NOT EXISTS collections (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL COLLATE NOCASE UNIQUE CHECK (length(name) BETWEEN 1 AND 100),
    description TEXT CHECK (length(description) BETWEEN 1 AND 1500)
);

-- Only explicit exclusions need a negative record. Ordinary nonmatches
-- leave no rows after processing.
CREATE TABLE IF NOT EXISTS collection_members (
    collection_id INTEGER NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    source TEXT NOT NULL CHECK (source IN ('manual','automatic','excluded')),
    PRIMARY KEY(collection_id, document_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS member_document ON collection_members(document_id, collection_id);

-- The non-reusable job ID is also the generation of this comparison.
-- Removing or superseding a job invalidates any response already in flight.
CREATE TABLE IF NOT EXISTS collection_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    collection_id INTEGER NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    next_ordinal INTEGER NOT NULL DEFAULT 0 CHECK (next_ordinal >= 0),
    UNIQUE(collection_id, document_id)
);
CREATE INDEX IF NOT EXISTS match_document ON collection_jobs(document_id);
CREATE INDEX IF NOT EXISTS match_batch ON collection_jobs(collection_id, id);

CREATE VIEW IF NOT EXISTS collection_summary AS
    SELECT id, name, description,
        (SELECT count(*) FROM collection_members
            WHERE collection_id=c.id AND source<>'excluded') AS member_count,
        (SELECT count(*) FROM collection_jobs WHERE collection_id=c.id) AS pending
    FROM collections c;
