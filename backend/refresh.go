package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

func (a *app) initRefresh() error {
	err := transaction(a.db, func(tx *sql.Tx) error {
		if err := execAll(tx, schema("refresh.sql")); err != nil {
			return err
		}
		add := func(table, name, definition string) error {
			ok, err := hasColumn(tx, table, name)
			if err != nil || ok {
				return err
			}
			return execAll(tx, "ALTER TABLE "+table+" ADD COLUMN "+name+" "+definition)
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
	if err = initImages(a.db); err != nil {
		return err
	}
	return execAll(a.db, `DELETE FROM previous_chunks WHERE document_id IN
        (SELECT document_id FROM ocr_refresh WHERE state='applied')`)
}

func (a *app) reprocess(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	params, err := documentQuery(r, "revision")
	if err != nil {
		return err
	}
	err = transaction(a.db, func(tx *sql.Tx) error {
		var path, status string
		var corrections *string
		err := tx.QueryRow("SELECT path,page_corrections,status FROM documents WHERE id=?", id).Scan(&path, &corrections, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return missing()
		}
		if err != nil {
			return err
		}
		if params.Has("revision") && params.Get("revision") != revision(path, corrections) {
			return stale()
		}
		if info, e := os.Stat(path); e != nil || !info.Mode().IsRegular() {
			return missing()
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
	notify(a.refreshWake)
	notify(a.wake)
	notify(a.imageCleanup)
	return a.one(w, id, false, 202)
}

type stagedRefresh struct {
	id              int64
	requested       *int64
	title, untitled *string
}

func (a *app) applyNext(ctx context.Context, requestedOnly bool) (bool, error) {
	var s stagedRefresh
	err := a.reads.QueryRow(`SELECT document_id,requested_at,suggested_title,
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
		title, err := a.client().title(ctx, *s.untitled)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			var p *providerError
			if errors.As(err, &p) && (p.kind == "connect" || p.kind == "timeout" || p.kind == "body" || p.status >= 500) {
				return false, err
			}
			log.Printf("Title generation failed for document %d: %v", s.id, err)
			return true, transaction(a.db, func(tx *sql.Tx) error {
				owned, err := changed(tx.Exec(`UPDATE ocr_refresh SET state='failed',error='metadata-failed',
                    markdown=NULL,page_ranges=NULL,page_corrections=NULL
                    WHERE document_id=? AND state='staged' AND requested_at=?`, s.id, s.requested))
				if err != nil || !owned {
					return err
				}
				return discardParts(tx, s.id)
			})
		}
		s.title = &title
		ms = elapsedMS(start)
	}
	err = transaction(a.db, func(tx *sql.Tx) error { return a.publishRefresh(tx, s, ms) })
	if err == nil {
		a.finishFiles(s.id)
	}
	return true, err
}

// Switch the reader, image manifest, duplicate fingerprint and chunk list
// atomically. A bulk refresh keeps the current title. A user request replaces it.
func (a *app) publishRefresh(tx *sql.Tx, s stagedRefresh, extraMS float64) error {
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
	if err = publishText(tx, id); err != nil {
		return err
	}
	if different || manual {
		if err = a.replacePassages(tx, id); err != nil {
			return err
		}
		if err = queueDocument(tx, id); err != nil {
			return err
		}
	}
	if err = publishImages(tx, id, different); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM previous_chunks WHERE document_id=?", id); err != nil {
		return err
	}
	ready, err := exists(tx, "SELECT 1 FROM document_chunks WHERE document_id=?", id)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("No passages after OCR refresh")
	}
	if ocrMS != nil {
		if err = record(tx, "ocr", *ocrMS); err != nil {
			return err
		}
	}
	if metadataMS != nil || manual {
		if metadataMS != nil {
			extraMS += *metadataMS
		}
		if err = record(tx, "metadata", extraMS); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE ocr_refresh SET state='applied',markdown=NULL,page_ranges=NULL,
        page_corrections=NULL,suggested_title=NULL,requested_at=NULL WHERE document_id=?`, id)
	return err
}
