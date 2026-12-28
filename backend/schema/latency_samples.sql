CREATE TABLE IF NOT EXISTS latency_samples (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL CHECK (name IN ('ocr','metadata','embedding','rerank','search')),
    duration_ms REAL NOT NULL CHECK (duration_ms BETWEEN 0 AND 1.7976931348623157e308)
);
CREATE INDEX IF NOT EXISTS latency_by_name ON latency_samples(name,id);
CREATE TRIGGER IF NOT EXISTS trim_latency_samples
AFTER INSERT ON latency_samples BEGIN
    DELETE FROM latency_samples WHERE name=NEW.name AND id <= (
        SELECT id FROM latency_samples WHERE name=NEW.name
        ORDER BY id DESC LIMIT 1 OFFSET 10000
    );
END;
