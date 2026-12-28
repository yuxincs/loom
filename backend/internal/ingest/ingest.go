package ingest

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"time"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/index"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/metadata"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/ocr"
	"github.com/yuxincs/loom/backend/internal/processing"
)

type upload struct {
	id              int64
	path, stage     string
	attempts, pages int
	untitled        *string
}

func (w *Worker) retryDelay() (time.Duration, error) {
	var seconds float64
	err := w.Reads.QueryRow(`SELECT max(0.0,retry_at-unixepoch('subsec'))
        FROM ingest_jobs JOIN documents ON id=document_id
        WHERE status='processing' ORDER BY retry_at,document_id LIMIT 1`).Scan(&seconds)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	return time.Duration(seconds * float64(time.Second)), err
}

func (w *Worker) advance(ctx context.Context) (bool, error) {
	var j upload
	err := w.Reads.QueryRow(`SELECT id,path,stage,attempts,coalesce(pages,0),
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
		err = w.indexUpload(ctx, j)
	} else {
		var out *processing.Result
		start := time.Now()
		c := w.Models.Client()
		out, err = w.readUpload(ctx, c, &j)
		if err == nil {
			ms := metrics.ElapsedMS(start)
			if out.Title == nil && c.LocalMetadata() {
				started := time.Now()
				if title, e := metadata.LocalTitle(out.Markdown); e == nil {
					out.Title = &title
				}
				elapsed := metrics.ElapsedMS(started)
				out.MetadataMS = &elapsed
			}
			return true, w.checkpointUpload(j, out, ms)
		}
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if err != nil {
		w.Images.Wake()
		retry := retryable(err, j.attempts)
		log.Printf("Upload %d stage %s failed, retry=%t", j.id, j.stage, retry)
		if err = w.fail(j, retry); err != nil {
			return true, err
		}
		if retry {
			return true, nil
		}
	}
	w.Files.Wake()
	return true, nil
}

func (w *Worker) readUpload(ctx context.Context, c *inference.Client, j *upload) (*processing.Result, error) {
	data, err := os.ReadFile(j.path)
	if err != nil {
		return nil, err
	}
	if j.pages == 0 {
		j.pages = 1
		if media.MIME(data) == "application/pdf" {
			j.pages, err = media.PDFPageCount(ctx, j.path)
			if err != nil {
				return nil, err
			}
		}
	}
	return w.Recognizer.Recognize(ctx, c, data, j.pages)
}

// The crop reservations stay locked until their database references commit.
// A rollback or a deletion that won the race makes them eligible for cleanup.
func (w *Worker) checkpointUpload(j upload, out *processing.Result, ms float64) error {
	var updated bool
	err := db.Transaction(w.DB, func(tx *sql.Tx) error {
		var err error
		updated, err = db.Changed(tx.Exec(`UPDATE documents SET title=CASE WHEN title='' THEN coalesce(?1,'') ELSE title END,
              content=?2,page_ranges=?3,pages=?4,page_corrections=?7
            WHERE id=?5 AND path=?6 AND status='processing'
            AND EXISTS(SELECT 1 FROM ingest_jobs WHERE document_id=?5 AND stage='ocr')`,
			out.Title, out.Markdown, db.NullableJSON(out.Ranges), j.pages, j.id, j.path, db.NullableJSON(out.Corrections)))
		if err != nil || !updated {
			return err
		}
		if err = images.Insert(tx, j.id, nil, out.Crops); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE ingest_jobs SET stage='index',attempts=0,retry_at=0 WHERE document_id=?", j.id); err != nil {
			return err
		}
		if err = metrics.Record(tx, "ocr", ms); err != nil {
			return err
		}
		if out.MetadataMS != nil {
			return metrics.Record(tx, "metadata", *out.MetadataMS)
		}
		return nil
	})
	if out.Batch != nil {
		err = errors.Join(err, out.Batch.Close())
	}
	// The worker retries a failed transaction. Its delayed wake also
	// drains any reservations left behind by the failed checkpoint.
	if err != nil {
		return err
	}
	if !updated {
		w.Images.Wake()
	} else {
		w.Files.Finish(j.id)
	}
	return nil
}

func (w *Worker) indexUpload(ctx context.Context, j upload) error {
	if j.untitled != nil {
		start := time.Now()
		title, err := w.Models.Client().Title(ctx, *j.untitled)
		if err != nil {
			return err
		}
		ms := metrics.ElapsedMS(start)
		err = db.Transaction(w.DB, func(tx *sql.Tx) error {
			ok, err := db.Changed(tx.Exec(`UPDATE documents SET title=? WHERE id=? AND title='' AND status='processing'
                AND EXISTS(SELECT 1 FROM ingest_jobs WHERE document_id=? AND stage='index')`, title, j.id, j.id))
			if err != nil || !ok {
				return err
			}
			return metrics.Record(tx, "metadata", ms)
		})
		if err != nil {
			return err
		}
		w.Files.Finish(j.id)
	}
	err := db.Transaction(w.DB, func(tx *sql.Tx) error {
		owned, err := db.Changed(tx.Exec("DELETE FROM ingest_jobs WHERE document_id=? AND stage='index'", j.id))
		if err != nil || !owned {
			return err
		}
		_, model, _ := w.Models.IndexingState()
		if err = index.WritePassages(tx, j.id, model); err != nil {
			return err
		}
		ok, err := db.Changed(tx.Exec("UPDATE documents SET status='ready' WHERE id=? AND status='processing'", j.id))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("Document changed while indexing")
		}
		if err = duplicates.PublishText(tx, j.id); err != nil {
			return err
		}
		return collections.QueueDocument(tx, j.id)
	})
	if err == nil {
		w.WakeCollections()
	}
	return err
}

func retryable(err error, attempts int) bool {
	if errors.Is(err, ocr.ErrRejected) {
		return false
	}
	var p *inference.Error
	if !errors.As(err, &p) || p.Status == 502 || p.Kind == "decode" {
		return attempts < 4
	}
	switch p.Status {
	case 400, 413, 415, 422:
		return false
	}
	return true
}

func (w *Worker) fail(j upload, retry bool) error {
	return db.Transaction(w.DB, func(tx *sql.Tx) error {
		if retry {
			delay := min(2<<min(j.attempts, 8), 300)
			_, err := tx.Exec(`UPDATE ingest_jobs SET attempts=attempts+1,retry_at=unixepoch()+?
              WHERE document_id=? AND stage=?`, delay, j.id, j.stage)
			return err
		}
		ok, err := db.Changed(tx.Exec("DELETE FROM ingest_jobs WHERE document_id=? AND stage=?", j.id, j.stage))
		if err != nil || !ok {
			return err
		}
		_, err = tx.Exec("UPDATE documents SET status='failed' WHERE id=? AND status='processing'", j.id)
		return err
	})
}
