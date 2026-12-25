-- Index documents once, regardless of how many chunks cover each page.
-- External content keeps the original OCR in documents as the source of truth.
CREATE VIRTUAL TABLE IF NOT EXISTS documents_fts USING fts5(
    title, content, tags, date,
    content='documents', content_rowid='id',
    tokenize='unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS documents_fts_insert AFTER INSERT ON documents BEGIN
    INSERT INTO documents_fts(rowid, title, content, tags, date)
    VALUES (new.id, new.title, new.content, new.tags, new.date);
END;

CREATE TRIGGER IF NOT EXISTS documents_fts_delete AFTER DELETE ON documents BEGIN
    INSERT INTO documents_fts(documents_fts, rowid, title, content, tags, date)
    VALUES ('delete', old.id, old.title, old.content, old.tags, old.date);
END;

CREATE TRIGGER IF NOT EXISTS documents_fts_update
AFTER UPDATE OF id, title, content, tags, date ON documents
WHEN old.id IS NOT new.id OR old.title IS NOT new.title OR old.content IS NOT new.content
     OR old.tags IS NOT new.tags OR old.date IS NOT new.date
BEGIN
    INSERT INTO documents_fts(documents_fts, rowid, title, content, tags, date)
    VALUES ('delete', old.id, old.title, old.content, old.tags, old.date);
    INSERT INTO documents_fts(rowid, title, content, tags, date)
    VALUES (new.id, new.title, new.content, new.tags, new.date);
END;

INSERT INTO documents_fts(documents_fts) VALUES ('rebuild');
