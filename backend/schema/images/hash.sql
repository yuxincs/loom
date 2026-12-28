-- Null identifies images from older OCR responses, rendered from the original.
ALTER TABLE document_images ADD COLUMN sha256 TEXT
    CHECK (sha256 IS NULL OR (length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'));
