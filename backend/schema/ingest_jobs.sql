CREATE TABLE IF NOT EXISTS ingest_jobs (
   document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
   stage TEXT NOT NULL DEFAULT 'ocr' CHECK (stage IN ('ocr','index')),
   attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts>=0),
   retry_at INTEGER NOT NULL DEFAULT 0
 );
 CREATE INDEX IF NOT EXISTS ingest_due ON ingest_jobs(retry_at,document_id);
 INSERT OR IGNORE INTO ingest_jobs(document_id)
     SELECT id FROM documents WHERE status='processing';
