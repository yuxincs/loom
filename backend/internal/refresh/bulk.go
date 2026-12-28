package refresh

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/ocr"
	"github.com/yuxincs/loom/backend/internal/pages"
	"github.com/yuxincs/loom/backend/internal/processing"
)

type job struct {
	id         int64
	path, mime string
}

func (r *Service) next(requestedOnly bool) (*job, error) {
	var j job
	err := r.deps.Reads.QueryRow(`SELECT id,path,mime FROM documents JOIN ocr_refresh ON id=document_id
        WHERE state='pending' AND (status='ready' OR (status='failed' AND requested_at IS NOT NULL))
          AND (NOT ? OR requested_at IS NOT NULL) ORDER BY requested_at IS NULL,requested_at,id LIMIT 1`, requestedOnly).Scan(&j.id, &j.path, &j.mime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &j, err
}

func discardParts(q db.Querier, id int64) error {
	if _, err := q.Exec("DELETE FROM ocr_refresh_parts WHERE document_id=?", id); err != nil {
		return err
	}
	_, err := q.Exec("DELETE FROM document_images WHERE document_id=? AND stage_page IS NOT NULL", id)
	return err
}

func (r *Service) prepare(action string) error {
	switch action {
	case "--resume":
		return nil
	case "--start", "--retry":
	default:
		return errors.New("Expected --start, --resume or --retry")
	}
	return db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
		if action == "--retry" {
			return db.ExecAll(tx, "UPDATE ocr_refresh SET state='pending',error=NULL WHERE state='failed'")
		}
		active, err := db.Exists(tx, "SELECT 1 FROM ocr_refresh WHERE state IN ('pending','staged')")
		if err != nil {
			return err
		}
		if active {
			return errors.New("Refresh in progress, use --resume")
		}
		return db.ExecAll(tx, `DELETE FROM document_images WHERE stage_page IS NOT NULL;
            DELETE FROM ocr_refresh;
            INSERT INTO ocr_refresh(document_id) SELECT id FROM documents WHERE status='ready';`)
	})
}

func ocrStatus(err error) int {
	if errors.Is(err, ocr.ErrRejected) {
		return 422
	}
	var p *inference.Error
	if errors.As(err, &p) {
		return p.Status
	}
	return 0
}

func (r *Service) fail(j job, err error) error {
	code := ocrStatus(err)
	var p *inference.Error
	var ioErr *os.PathError
	var syntax *json.SyntaxError
	if db.IsError(err) || errors.As(err, &p) && code != 400 && code != 413 && code != 415 && code != 422 && code != 502 ||
		errors.As(err, &ioErr) && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Refresh interrupted, use --resume: %w", err)
	}
	reason := "extraction-failed"
	switch {
	case code != 0:
		reason = fmt.Sprintf("ocr-http-%d", code)
	case errors.Is(err, os.ErrNotExist):
		reason = "missing-file"
	case errors.Is(err, ocr.ErrJSON), errors.As(err, &syntax):
		reason = "invalid-ocr-json"
	}
	_, err = r.deps.DB.Exec("UPDATE ocr_refresh SET state='failed',error=? WHERE document_id=? AND state='pending'", reason, j.id)
	log.Printf("Refresh %d failed (%s), retaining previous OCR", j.id, reason)
	return err
}

func (r *Service) process(ctx context.Context, action string, external, requestedOnly bool, override *inference.Client) error {
	if err := r.prepare(action); err != nil {
		return err
	}
	count := 0
	for ctx.Err() == nil {
		job, err := r.next(requestedOnly)
		if err != nil {
			return err
		}
		if job == nil {
			break
		}
		c := r.deps.Models.Client()
		if external {
			ok, err := db.HasTable(r.deps.Reads, "model_settings")
			if err != nil {
				return err
			}
			if ok {
				c, _, err = r.deps.Models.Load(r.deps.Reads)
				if err != nil {
					return err
				}
			}
		} else if override != nil {
			c = override
		}
		err = r.extract(ctx, c, *job)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if e := r.fail(*job, err); e != nil {
				return e
			}
		}
		if external {
			if err = signal(r.deps.Dir, '.'); err != nil {
				return err
			}
		} else {
			r.wakeConsumers()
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

type extraction struct {
	markdown          string
	title             *string
	ranges            pages.Ranges
	corrections       pages.Corrections
	pages             int
	ocrMS, metadataMS float64
}

func (r *Service) extract(ctx context.Context, c *inference.Client, j job) error {
	start := time.Now()
	source, err := j.load(ctx)
	if err != nil {
		return err
	}
	text := &extraction{markdown: source.markdown}
	var single *processing.Result
	switch {
	case source.image != nil:
		single, err = r.deps.Recognizer.Recognize(ctx, c, source.image, 1)
		if err != nil {
			return err
		}
		if single.Batch != nil {
			defer single.Batch.Close()
		}
		text.markdown, text.title = single.Markdown, single.Title
		text.ranges, text.corrections = single.Ranges, single.Corrections
		text.pages, text.ocrMS = 1, metrics.ElapsedMS(start)
		if single.MetadataMS != nil {
			text.metadataMS = *single.MetadataMS
		}
	case source.pages != 0:
		text, err = r.recognizePDF(ctx, c, j, source.pages, source.digest)
		if err != nil || text == nil {
			return err
		}
	}
	return db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
		var count, ms, metadata any
		if text.pages != 0 {
			count, ms, metadata = text.pages, text.ocrMS, text.metadataMS
		}
		ok, err := db.Changed(tx.Exec(`UPDATE ocr_refresh SET state='staged',markdown=?,page_ranges=?,
            page_corrections=?,pages=?,ocr_ms=?,metadata_ms=?,suggested_title=?
            WHERE document_id=? AND state='pending' AND EXISTS(SELECT 1 FROM documents WHERE id=? AND path=?)`,
			text.markdown, db.NullableJSON(text.ranges), db.NullableJSON(text.corrections), count, ms, metadata, text.title, j.id, j.id, j.path))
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
			if err = images.Insert(tx, j.id, &zero, single.Crops); err != nil {
				return err
			}
		}
		_, err = tx.Exec("DELETE FROM ocr_refresh_parts WHERE document_id=?", j.id)
		return err
	})
}
