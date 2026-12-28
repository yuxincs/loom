CREATE TABLE IF NOT EXISTS document_fingerprints (
   document_id INTEGER PRIMARY KEY REFERENCES documents(id) ON DELETE CASCADE,
   file_sha256 BLOB CHECK(length(file_sha256)=32),
   text_sha256 BLOB CHECK(length(text_sha256)=32)
);
CREATE INDEX IF NOT EXISTS fingerprint_file ON document_fingerprints(file_sha256);
CREATE INDEX IF NOT EXISTS fingerprint_text ON document_fingerprints(text_sha256);
CREATE VIEW IF NOT EXISTS document_matches AS
   SELECT f.document_id, p.document_id AS other_id,
          CASE WHEN p.file_sha256=f.file_sha256 THEN 'file' ELSE 'text' END AS kind
   FROM document_fingerprints f JOIN document_fingerprints p
     ON (p.file_sha256=f.file_sha256 OR p.text_sha256=f.text_sha256)
     AND p.document_id<>f.document_id;
CREATE VIEW IF NOT EXISTS duplicate_documents AS
   SELECT document_id FROM document_fingerprints WHERE file_sha256 IN
     (SELECT file_sha256 FROM document_fingerprints WHERE file_sha256 IS NOT NULL
      GROUP BY file_sha256 HAVING count(*)>1)
   UNION
   SELECT document_id FROM document_fingerprints WHERE text_sha256 IN
     (SELECT text_sha256 FROM document_fingerprints WHERE text_sha256 IS NOT NULL
      GROUP BY text_sha256 HAVING count(*)>1);
