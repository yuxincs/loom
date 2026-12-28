package document

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/search"
	"github.com/yuxincs/loom/backend/internal/textutil"
)

// Document contains the fields projected for a listing or a full reader view.
type Document map[string]any

// Only project processing state for rows returned to the caller. Detail,
// listing and search use the same read snapshot and cache revision.
const selectDocument = `SELECT id,title,date,pages,mime,path,content,status,page_ranges,page_corrections,
    CASE WHEN ?2 IS NOT NULL THEN (
        SELECT c.start_char FROM document_chunks c
        WHERE c.document_id=documents.id AND c.ordinal=?2
          AND c.model=?3 AND c.text=?4 AND c.end_char-c.start_char=length(c.text)
          AND NOT EXISTS (SELECT 1 FROM previous_chunks p
                          WHERE p.document_id=c.document_id AND p.model=c.model)
    ) END AS passage_start,
    EXISTS(SELECT 1 FROM edited_documents WHERE document_id=documents.id) AS edited,
    (SELECT count(*) FROM document_matches WHERE document_id=documents.id) AS duplicate_count,
    EXISTS(SELECT 1 FROM ocr_refresh WHERE document_id=documents.id
           AND requested_at IS NOT NULL AND state='failed') AS reprocess_failed,
    CASE
        WHEN EXISTS(SELECT 1 FROM ocr_refresh WHERE document_id=documents.id
                    AND requested_at IS NOT NULL AND state IN ('pending','staged')) THEN 'ocr'
        WHEN status='failed' THEN NULL
        WHEN status='processing' THEN (
            SELECT CASE stage WHEN 'ocr' THEN 'ocr' WHEN 'index' THEN 'indexing' END
              FROM ingest_jobs WHERE document_id=documents.id)
        WHEN EXISTS(SELECT 1 FROM pending_embeddings
                    WHERE document_id=documents.id) THEN 'indexing'
        WHEN EXISTS(SELECT 1 FROM collection_jobs WHERE document_id=documents.id) THEN 'matching'
    END AS processing_stage FROM documents WHERE id=?1`

func getDocument(ctx context.Context, tx *sql.Tx, id int64, term string, full bool, model string, ordinal *int) (Document, string, error) {
	var passage *string
	if ordinal != nil {
		err := tx.QueryRowContext(ctx, "SELECT text FROM searchable_chunks WHERE document_id=? AND ordinal=? AND model=?", id, *ordinal, model).Scan(&passage)
		if err != nil {
			return nil, "", err
		}
	}
	var title, date, mime, path, body, status string
	var pages, offset *int
	var ranges, corrections, stage *string
	var edited, failed bool
	var duplicateCount int
	err := tx.QueryRowContext(ctx, selectDocument, id, ordinal, model, passage).Scan(&id, &title, &date, &pages, &mime, &path, &body, &status, &ranges, &corrections, &offset, &edited, &duplicateCount, &failed, &stage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", problem.ErrMissing
	}
	if err != nil {
		return nil, "", err
	}
	ids, err := collections.IDs(ctx, tx, id)
	if err != nil {
		return nil, "", err
	}
	if pages != nil && *pages <= 0 {
		pages = nil
	}
	info, err := os.Stat(path)
	original := err == nil && info.Mode().IsRegular()
	d := Document{
		"id": id, "title": title, "date": date, "pages": pages, "mime": mime, "original": original,
		"revision": files.Revision(path, corrections), "collection_ids": ids, "duplicate_count": duplicateCount, "status": status,
	}
	if edited || files.Corrected(corrections) {
		d["modified"] = true
	}
	if stage != nil {
		if status == "failed" && *stage == "ocr" {
			d["status"] = "processing"
		}
		d["processing_stage"] = *stage
	}
	if failed {
		d["reprocess_failed"] = true
	}
	if title == "" {
		d["title"] = "Untitled"
		if d["status"] == "processing" {
			d["title"] = "Processing document"
		}
	}
	manifest, err := images.Manifest(ctx, tx, id)
	if err != nil {
		return nil, "", err
	}
	similar := []map[string]any{}
	if duplicateCount != 0 {
		similar, err = duplicates.Matches(ctx, tx, id)
		if err != nil {
			return nil, "", err
		}
	}
	// Keep the same sorted, compact JSON used by the previous server. This
	// digest must change when reader data changes, never for query highlights.
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err = encoder.Encode([]any{d, ranges, manifest, similar}); err != nil {
		return nil, "", err
	}
	h := sha256.New()
	h.Write(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	h.Write([]byte(body))
	d["detail_revision"] = fmt.Sprintf("%x", h.Sum(nil))

	if passage != nil {
		snippet, skip := search.PassageSnippet(*passage, term)
		d["snippet"] = snippet
		if offset != nil {
			// Stored offsets include the title and newline. Client ranges
			// address only OCR text, counting Unicode code points.
			prefix := utf8.RuneCountInString(title) + 1
			start := *offset + skip - prefix
			end := start + utf8.RuneCountInString(snippet)
			if end > max(0, start) && strings.HasPrefix(textutil.Skip(title+"\n"+body, *offset), *passage) {
				d["snippet_range"] = map[string]int{"start": max(0, start), "end": end}
			}
		}
	} else {
		snippet, span, err := search.KeywordSnippet(ctx, tx, id, body, term)
		if err != nil {
			return nil, "", err
		}
		d["snippet"] = snippet
		if span != nil {
			d["snippet_range"] = span
		}
	}
	if full {
		d["content"] = body
		d["images"] = manifest
		d["duplicate_matches"] = similar
		for field, raw := range map[string]*string{"page_ranges": ranges, "page_corrections": corrections} {
			if raw == nil {
				d[field] = []any{}
			} else {
				d[field] = json.RawMessage(*raw)
			}
		}
	}
	return d, path, nil
}

// Get reads a full document and the revision of its associated reader data.
func (s *Service) Get(id int64) (Document, error) {
	var doc Document
	var path string
	err := db.Transaction(s.deps.Reads, func(tx *sql.Tx) error {
		var err error
		doc, path, err = getDocument(s.deps.Root, tx, id, "", true, "", nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	if doc["mime"] == "application/pdf" && doc["original"] == true && doc["pages"] == (*int)(nil) {
		ctx, cancel := context.WithTimeout(s.deps.Root, 5*time.Second)
		defer cancel()
		if count, err := media.PDFPageCount(ctx, path); err == nil {
			doc["pages"] = count
		}
	}
	return doc, nil
}

// Delete retires the document and its files atomically before waking cleanup.
func (s *Service) Delete(id int64) error {
	// Cascades and file retirement triggers run in this same transaction.
	err := db.Transaction(s.deps.DB, func(tx *sql.Tx) error {
		deleted, err := db.Changed(tx.Exec("DELETE FROM documents WHERE id=?", id))
		if err != nil {
			return err
		}
		if !deleted {
			return problem.ErrMissing
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.deps.WakeImages()
	s.deps.Files.Wake()
	s.deps.WakeIndex()
	s.deps.Files.Finish(id)
	return nil
}
