package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"modernc.org/sqlite"
)

type refreshJob struct {
	id         int64
	path, mime string
}

func (a *app) nextRefresh(requestedOnly bool) (*refreshJob, error) {
	var j refreshJob
	err := a.reads.QueryRow(`SELECT id,path,mime FROM documents JOIN ocr_refresh ON id=document_id
        WHERE state='pending' AND (status='ready' OR (status='failed' AND requested_at IS NOT NULL))
          AND (NOT ? OR requested_at IS NOT NULL) ORDER BY requested_at IS NULL,requested_at,id LIMIT 1`, requestedOnly).Scan(&j.id, &j.path, &j.mime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &j, err
}

func discardParts(q dbtx, id int64) error {
	if _, err := q.Exec("DELETE FROM ocr_refresh_parts WHERE document_id=?", id); err != nil {
		return err
	}
	_, err := q.Exec("DELETE FROM document_images WHERE document_id=? AND stage_page IS NOT NULL", id)
	return err
}

func (a *app) prepareRefresh(action string) error {
	switch action {
	case "--resume":
		return nil
	case "--start", "--retry":
	default:
		return errors.New("Expected --start, --resume or --retry")
	}
	return transaction(a.db, func(tx *sql.Tx) error {
		if action == "--retry" {
			return execAll(tx, "UPDATE ocr_refresh SET state='pending',error=NULL WHERE state='failed'")
		}
		active, err := exists(tx, "SELECT 1 FROM ocr_refresh WHERE state IN ('pending','staged')")
		if err != nil {
			return err
		}
		if active {
			return errors.New("Refresh in progress, use --resume")
		}
		return execAll(tx, `DELETE FROM document_images WHERE stage_page IS NOT NULL;
            DELETE FROM ocr_refresh;
            INSERT INTO ocr_refresh(document_id) SELECT id FROM documents WHERE status='ready';`)
	})
}

func ocrStatus(err error) int {
	if errors.Is(err, errRejected) {
		return 422
	}
	var p *providerError
	if errors.As(err, &p) {
		return p.status
	}
	return 0
}

func (a *app) refreshFailure(j refreshJob, err error) error {
	code := ocrStatus(err)
	var dbErr *sqlite.Error
	var p *providerError
	var ioErr *os.PathError
	var syntax *json.SyntaxError
	if errors.As(err, &dbErr) || errors.As(err, &p) && code != 400 && code != 413 && code != 415 && code != 422 && code != 502 ||
		errors.As(err, &ioErr) && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Refresh interrupted, use --resume: %w", err)
	}
	reason := "extraction-failed"
	switch {
	case code != 0:
		reason = fmt.Sprintf("ocr-http-%d", code)
	case errors.Is(err, os.ErrNotExist):
		reason = "missing-file"
	case errors.Is(err, errOCRJSON), errors.As(err, &syntax):
		reason = "invalid-ocr-json"
	}
	_, err = a.db.Exec("UPDATE ocr_refresh SET state='failed',error=? WHERE document_id=? AND state='pending'", reason, j.id)
	log.Printf("Refresh %d failed (%s), retaining previous OCR", j.id, reason)
	return err
}

func (a *app) processRefresh(ctx context.Context, action string, external, requestedOnly bool, override *provider) error {
	if err := a.prepareRefresh(action); err != nil {
		return err
	}
	count := 0
	for ctx.Err() == nil {
		job, err := a.nextRefresh(requestedOnly)
		if err != nil {
			return err
		}
		if job == nil {
			break
		}
		c := a.client()
		if external {
			ok, err := hasTable(a.reads, "model_settings")
			if err != nil {
				return err
			}
			if ok {
				c, _, err = a.models.load(a.reads)
				if err != nil {
					return err
				}
			}
		} else if override != nil {
			c = override
		}
		err = a.extractRefresh(ctx, c, *job)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if e := a.refreshFailure(*job, err); e != nil {
				return e
			}
		}
		if external {
			if err = signalRefresh(a.dir, '.'); err != nil {
				return err
			}
		} else {
			notify(a.wake)
			notify(a.imageCleanup)
		}
		count++
		if count%10 == 0 {
			fmt.Printf("Processed %d refresh jobs\n", count)
		}
	}
	if count > 0 {
		fmt.Printf("Refresh jobs processed: %d\n", count)
	}
	return ctx.Err()
}

type refreshText struct {
	markdown          string
	title             *string
	ranges            pageRanges
	corrections       pageCorrections
	pages             int
	ocrMS, metadataMS float64
}

func (a *app) extractRefresh(ctx context.Context, c *provider, j refreshJob) error {
	start := time.Now()
	source, err := j.load(ctx)
	if err != nil {
		return err
	}
	text := &refreshText{markdown: source.markdown}
	var single *ocrResult
	switch {
	case source.image != nil:
		single, err = a.recognize(ctx, c, source.image, 1)
		if err != nil {
			return err
		}
		if single.Batch != nil {
			defer single.Batch.Close()
		}
		text.markdown, text.title = single.Markdown, single.Title
		text.ranges, text.corrections = single.Ranges, single.Corrections
		text.pages, text.ocrMS = 1, elapsedMS(start)
		if single.MetadataMS != nil {
			text.metadataMS = *single.MetadataMS
		}
	case source.pages != 0:
		text, err = a.recognizePDF(ctx, c, j, source.pages, source.digest)
		if err != nil || text == nil {
			return err
		}
	}
	return transaction(a.db, func(tx *sql.Tx) error {
		var pages, ms, metadata any
		if text.pages != 0 {
			pages, ms, metadata = text.pages, text.ocrMS, text.metadataMS
		}
		ok, err := changed(tx.Exec(`UPDATE ocr_refresh SET state='staged',markdown=?,page_ranges=?,
            page_corrections=?,pages=?,ocr_ms=?,metadata_ms=?,suggested_title=?
            WHERE document_id=? AND state='pending' AND EXISTS(SELECT 1 FROM documents WHERE id=? AND path=?)`,
			text.markdown, nullableJSON(text.ranges), nullableJSON(text.corrections), pages, ms, metadata, text.title, j.id, j.id, j.path))
		if err != nil || !ok {
			return err
		}
		if single != nil || text.pages == 0 {
			if err = discardParts(tx, j.id); err != nil {
				return err
			}
		}
		if single != nil {
			zero := 0
			if err = insertImages(tx, j.id, &zero, single.Crops); err != nil {
				return err
			}
		}
		_, err = tx.Exec("DELETE FROM ocr_refresh_parts WHERE document_id=?", j.id)
		return err
	})
}
