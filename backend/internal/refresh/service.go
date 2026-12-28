// Package refresh coordinates resumable OCR and publishes reprocessed documents.
package refresh

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/index"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/processing"
	"github.com/yuxincs/loom/backend/internal/settings"
	"github.com/yuxincs/loom/backend/internal/worker"
)

// Dependencies share recognition and document storage with the upload pipeline.
type Dependencies struct {
	Dir        string
	DB, Reads  *sql.DB
	Models     *settings.Manager
	Images     *images.Store
	Files      *files.Store
	WakeIndex  func()
	Recognizer *processing.Recognizer
}

// Service manages refresh requests and the queue they wake.
type Service struct {
	deps Dependencies
	wake worker.Signal
}

func New(deps Dependencies) *Service {
	return &Service{deps: deps, wake: worker.NewSignal()}
}

func (r *Service) wakeConsumers() {
	r.deps.WakeIndex()
	r.deps.Images.Wake()
}

// Init prepares the refresh queue and the image tables used by staged results.
func (r *Service) Init() error {
	err := db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
		if err := db.ExecAll(tx, db.Schema("refresh.sql")); err != nil {
			return err
		}
		add := func(table, name, definition string) error {
			ok, err := db.HasColumn(tx, table, name)
			if err != nil || ok {
				return err
			}
			return db.ExecAll(tx, "ALTER TABLE "+table+" ADD COLUMN "+name+" "+definition)
		}
		if err := add("ocr_refresh_parts", "ocr_model", "TEXT"); err != nil {
			return err
		}
		if err := add("ocr_refresh", "requested_at", "INTEGER"); err != nil {
			return err
		}
		if err := add("ocr_refresh", "suggested_title", "TEXT"); err != nil {
			return err
		}
		for _, table := range []string{"documents", "ocr_refresh", "ocr_refresh_parts"} {
			for _, col := range []string{"page_ranges", "page_corrections"} {
				if err := add(table, col, fmt.Sprintf("TEXT CHECK (%[1]s IS NULL OR json_type(%[1]s)='array')", col)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err = r.deps.Images.Init(); err != nil {
		return err
	}
	return db.ExecAll(r.deps.DB, `DELETE FROM previous_chunks WHERE document_id IN
        (SELECT document_id FROM ocr_refresh WHERE state='applied')`)
}

// Request queues a single document for reprocessing. A supplied revision must still match.
func (r *Service) Request(id int64, revision *string) error {
	err := db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
		var path, status string
		var corrections *string
		err := tx.QueryRow("SELECT path,page_corrections,status FROM documents WHERE id=?", id).Scan(&path, &corrections, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return problem.ErrMissing
		}
		if err != nil {
			return err
		}
		if revision != nil && *revision != files.Revision(path, corrections) {
			return problem.ErrStale
		}
		if info, e := os.Stat(path); e != nil || !info.Mode().IsRegular() {
			return problem.ErrMissing
		}
		if status == "processing" {
			return nil
		}
		// Promote a queued refresh without replacing its checkpoints.
		_, err = tx.Exec(`INSERT INTO ocr_refresh(document_id,requested_at)
            VALUES(?,cast(unixepoch('subsec')*1000 AS INTEGER))
            ON CONFLICT(document_id) DO UPDATE SET
            state=CASE WHEN state='staged' THEN 'staged' ELSE 'pending' END,
            requested_at=CASE WHEN state IN ('pending','staged')
                THEN coalesce(requested_at,excluded.requested_at)
                ELSE excluded.requested_at END,error=NULL`, id)
		return err
	})
	if err != nil {
		return err
	}
	r.wake.Notify()
	r.wakeConsumers()
	return nil
}

type staged struct {
	id              int64
	requested       *int64
	title, untitled *string
}

// ApplyNext publishes one staged result, giving user requests priority.
func (r *Service) ApplyNext(ctx context.Context, requestedOnly bool) (bool, error) {
	var s staged
	err := r.deps.Reads.QueryRow(`SELECT document_id,requested_at,suggested_title,
        CASE WHEN requested_at IS NOT NULL AND suggested_title IS NULL THEN markdown END
        FROM ocr_refresh WHERE state='staged' AND (NOT ? OR requested_at IS NOT NULL)
        ORDER BY requested_at IS NULL,requested_at,document_id LIMIT 1`, requestedOnly).Scan(&s.id, &s.requested, &s.title, &s.untitled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var ms float64
	if s.untitled != nil {
		start := time.Now()
		title, err := r.deps.Models.Client().Title(ctx, *s.untitled)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			var p *inference.Error
			if errors.As(err, &p) && (p.Kind == "connect" || p.Kind == "timeout" || p.Kind == "body" || p.Status >= 500) {
				return false, err
			}
			log.Printf("Title generation failed for document %d: %v", s.id, err)
			return true, db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
				owned, err := db.Changed(tx.Exec(`UPDATE ocr_refresh SET state='failed',error='metadata-failed',
                    markdown=NULL,page_ranges=NULL,page_corrections=NULL
                    WHERE document_id=? AND state='staged' AND requested_at=?`, s.id, s.requested))
				if err != nil || !owned {
					return err
				}
				return discardParts(tx, s.id)
			})
		}
		s.title = &title
		ms = metrics.ElapsedMS(start)
	}
	err = db.Transaction(r.deps.DB, func(tx *sql.Tx) error { return r.publish(tx, s, ms) })
	if err == nil {
		r.deps.Files.Finish(s.id)
	}
	return true, err
}

// Switch the reader, image manifest, duplicate fingerprint and chunk list
// atomically. A bulk refresh keeps the current title. A user request replaces it.
func (r *Service) publish(tx *sql.Tx, s staged, extraMS float64) error {
	id := s.id
	manual := s.requested != nil
	if !manual {
		s.title = nil
	}
	var ocrMS, metadataMS *float64
	var different bool
	err := tx.QueryRow(`SELECT ocr_ms,metadata_ms,content<>markdown OR NOT EXISTS
        (SELECT 1 FROM document_chunks WHERE document_id=?1)
        FROM ocr_refresh JOIN documents ON id=document_id
        WHERE document_id=?1 AND state='staged' AND requested_at IS ?2`, id, s.requested).Scan(&ocrMS, &metadataMS, &different)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE documents AS d SET content=r.markdown,pages=coalesce(r.pages,d.pages),
        title=coalesce(?1,d.title),status='ready',page_corrections=r.page_corrections,
        page_ranges=CASE WHEN d.content=r.markdown AND d.pages IS r.pages
            THEN coalesce(r.page_ranges,d.page_ranges) ELSE r.page_ranges END
        FROM ocr_refresh AS r WHERE d.id=?2 AND r.document_id=d.id`, s.title, id)
	if err != nil {
		return err
	}
	if err = duplicates.PublishText(tx, id); err != nil {
		return err
	}
	if different || manual {
		_, model, _ := r.deps.Models.IndexingState()
		if err = index.WritePassages(tx, id, model); err != nil {
			return err
		}
		if err = collections.QueueDocument(tx, id); err != nil {
			return err
		}
	}
	if err = images.Publish(tx, id, different); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM previous_chunks WHERE document_id=?", id); err != nil {
		return err
	}
	ready, err := db.Exists(tx, "SELECT 1 FROM document_chunks WHERE document_id=?", id)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("No passages after OCR refresh")
	}
	if ocrMS != nil {
		if err = metrics.Record(tx, "ocr", *ocrMS); err != nil {
			return err
		}
	}
	if metadataMS != nil || manual {
		if metadataMS != nil {
			extraMS += *metadataMS
		}
		if err = metrics.Record(tx, "metadata", extraMS); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE ocr_refresh SET state='applied',markdown=NULL,page_ranges=NULL,
        page_corrections=NULL,suggested_title=NULL,requested_at=NULL WHERE document_id=?`, id)
	return err
}
