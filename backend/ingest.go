package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"time"
)

type ingestJob struct {
	id              int64
	path, stage     string
	attempts, pages int
	untitled        *string
}

func (a *app) ingestDelay() (time.Duration, error) {
	var seconds float64
	err := a.reads.QueryRow(`SELECT max(0.0,retry_at-unixepoch('subsec'))
        FROM ingest_jobs JOIN documents ON id=document_id
        WHERE status='processing' ORDER BY retry_at,document_id LIMIT 1`).Scan(&seconds)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	return time.Duration(seconds * float64(time.Second)), err
}

func (a *app) advanceIngest(ctx context.Context) (bool, error) {
	var j ingestJob
	err := a.reads.QueryRow(`SELECT id,path,stage,attempts,coalesce(pages,0),
           CASE WHEN stage='index' AND title='' THEN content END
        FROM ingest_jobs j JOIN documents ON id=j.document_id
        WHERE status='processing' AND retry_at<=unixepoch('subsec')
        ORDER BY retry_at,document_id LIMIT 1`).Scan(&j.id, &j.path, &j.stage, &j.attempts, &j.pages, &j.untitled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if j.stage == "index" {
		err = a.indexUpload(ctx, j)
	} else {
		var out *ocrResult
		start := time.Now()
		c := a.client()
		out, err = a.readUpload(ctx, c, &j)
		if err == nil {
			ms := elapsedMS(start)
			if out.Title == nil && c.localMetadata() {
				started := time.Now()
				if title, e := localTitle(out.Markdown); e == nil {
					out.Title = &title
				}
				elapsed := elapsedMS(started)
				out.MetadataMS = &elapsed
			}
			return true, a.checkpointUpload(j, out, ms)
		}
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if err != nil {
		notify(a.imageCleanup)
		retry := retryable(err, j.attempts)
		log.Printf("Upload %d stage %s failed, retry=%t", j.id, j.stage, retry)
		if err = a.failIngest(j, retry); err != nil {
			return true, err
		}
		if retry {
			return true, nil
		}
	}
	notify(a.fileWake)
	return true, nil
}

func (a *app) readUpload(ctx context.Context, c *provider, j *ingestJob) (*ocrResult, error) {
	data, err := os.ReadFile(j.path)
	if err != nil {
		return nil, err
	}
	if j.pages == 0 {
		j.pages = 1
		if scanMIME(data) == "application/pdf" {
			j.pages, err = pdfPageCount(ctx, j.path)
			if err != nil {
				return nil, err
			}
		}
	}
	return a.recognize(ctx, c, data, j.pages)
}

// The crop reservations stay locked until their database references commit.
// A rollback or a deletion that won the race makes them eligible for cleanup.
func (a *app) checkpointUpload(j ingestJob, out *ocrResult, ms float64) error {
	var updated bool
	err := transaction(a.db, func(tx *sql.Tx) error {
		var err error
		updated, err = changed(tx.Exec(`UPDATE documents SET title=CASE WHEN title='' THEN coalesce(?1,'') ELSE title END,
              content=?2,page_ranges=?3,pages=?4,page_corrections=?7
            WHERE id=?5 AND path=?6 AND status='processing'
            AND EXISTS(SELECT 1 FROM ingest_jobs WHERE document_id=?5 AND stage='ocr')`,
			out.Title, out.Markdown, nullableJSON(out.Ranges), j.pages, j.id, j.path, nullableJSON(out.Corrections)))
		if err != nil || !updated {
			return err
		}
		if err = insertImages(tx, j.id, nil, out.Crops); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE ingest_jobs SET stage='index',attempts=0,retry_at=0 WHERE document_id=?", j.id); err != nil {
			return err
		}
		if err = record(tx, "ocr", ms); err != nil {
			return err
		}
		if out.MetadataMS != nil {
			return record(tx, "metadata", *out.MetadataMS)
		}
		return nil
	})
	if out.Batch != nil {
		err = errors.Join(err, out.Batch.Close())
	}
	// A failed transaction is retried by indexWorker. Its delayed wake also
	// drains any reservations left behind by the failed checkpoint.
	if err != nil {
		return err
	}
	if !updated {
		notify(a.imageCleanup)
	} else {
		a.finishFiles(j.id)
	}
	return nil
}

func (a *app) indexUpload(ctx context.Context, j ingestJob) error {
	if j.untitled != nil {
		start := time.Now()
		title, err := a.client().title(ctx, *j.untitled)
		if err != nil {
			return err
		}
		ms := elapsedMS(start)
		err = transaction(a.db, func(tx *sql.Tx) error {
			ok, err := changed(tx.Exec(`UPDATE documents SET title=? WHERE id=? AND title='' AND status='processing'
                AND EXISTS(SELECT 1 FROM ingest_jobs WHERE document_id=? AND stage='index')`, title, j.id, j.id))
			if err != nil || !ok {
				return err
			}
			return record(tx, "metadata", ms)
		})
		if err != nil {
			return err
		}
		a.finishFiles(j.id)
	}
	err := transaction(a.db, func(tx *sql.Tx) error {
		owned, err := changed(tx.Exec("DELETE FROM ingest_jobs WHERE document_id=? AND stage='index'", j.id))
		if err != nil || !owned {
			return err
		}
		if err = a.replacePassages(tx, j.id); err != nil {
			return err
		}
		ok, err := changed(tx.Exec("UPDATE documents SET status='ready' WHERE id=? AND status='processing'", j.id))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("Document changed while indexing")
		}
		if err = publishText(tx, j.id); err != nil {
			return err
		}
		return queueDocument(tx, j.id)
	})
	if err == nil {
		notify(a.collectionWake)
	}
	return err
}

func retryable(err error, attempts int) bool {
	if errors.Is(err, errRejected) {
		return false
	}
	var p *providerError
	if !errors.As(err, &p) || p.status == 502 || p.kind == "decode" {
		return attempts < 4
	}
	switch p.status {
	case 400, 413, 415, 422:
		return false
	}
	return true
}

func (a *app) failIngest(j ingestJob, retry bool) error {
	return transaction(a.db, func(tx *sql.Tx) error {
		if retry {
			delay := min(2<<min(j.attempts, 8), 300)
			_, err := tx.Exec(`UPDATE ingest_jobs SET attempts=attempts+1,retry_at=unixepoch()+?
              WHERE document_id=? AND stage=?`, delay, j.id, j.stage)
			return err
		}
		ok, err := changed(tx.Exec("DELETE FROM ingest_jobs WHERE document_id=? AND stage=?", j.id, j.stage))
		if err != nil || !ok {
			return err
		}
		_, err = tx.Exec("UPDATE documents SET status='failed' WHERE id=? AND status='processing'", j.id)
		return err
	})
}
