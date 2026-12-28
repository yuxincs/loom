// Package ingest resumes uploads and builds the passage index from durable work in SQLite.
package ingest

import (
	"context"
	"database/sql"
	"log"
	"os"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/index"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/processing"
	"github.com/yuxincs/loom/backend/internal/refresh"
	"github.com/yuxincs/loom/backend/internal/settings"
	"github.com/yuxincs/loom/backend/internal/vector"
	"github.com/yuxincs/loom/backend/internal/worker"
)

// Worker processes new uploads, staged OCR refreshes and pending embeddings in that order.
type Worker struct {
	DB, Reads       *sql.DB
	Models          *settings.Manager
	Images          *images.Store
	Files           *files.Store
	Refresh         *refresh.Service
	Wake            worker.Signal
	WakeCollections func()
	Recognizer      *processing.Recognizer
	Metrics         *metrics.Recorder
}

// Run drains work serially until canceled. A wakeup or retry deadline interrupts idle waits.
func (w *Worker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		err := w.drain(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("Index worker failed: %v", err)
		}
		if !w.Wake.Wait(ctx, 5*time.Second) {
			return
		}
		w.Images.Wake()
	}
}

func (w *Worker) waitForWork(ctx context.Context, delay time.Duration) error {
	due, err := w.retryDelay()
	if err != nil {
		return err
	}
	if due >= 0 && (delay < 0 || due < delay) {
		delay = due
	}
	w.Wake.Wait(ctx, delay)
	return ctx.Err()
}

func (w *Worker) discover(ctx context.Context, c *inference.Client, deferred bool) (*vector.Model, error) {
	model, err := c.Discover(ctx)
	if err == nil {
		return model, nil
	}
	var pending bool
	if dbErr := w.Reads.QueryRow(`SELECT EXISTS(SELECT 1 FROM pending_embeddings)
        OR EXISTS(SELECT 1 FROM ocr_refresh WHERE state='staged'
            AND (NOT ? OR requested_at IS NOT NULL))`, deferred).Scan(&pending); dbErr != nil {
		return nil, dbErr
	}
	delay := time.Duration(-1)
	if pending {
		log.Printf("Indexing waiting for AI: %v", err)
		delay = 5 * time.Second
	}
	return nil, w.waitForWork(ctx, delay)
}

func (w *Worker) drain(ctx context.Context) error {
	_, deferred := os.LookupEnv("LOOM_DEFER_REFRESH")
	first := index.Cursor{Ordinal: -1}
	after := first
	var checkModel time.Time
	for ctx.Err() == nil {
		advanced, err := w.advance(ctx)
		if err != nil {
			return err
		}
		if advanced {
			after = first
			continue
		}
		c, model, indexCtx := w.Models.IndexingState()
		if model == nil || c.LegacyEmbedding() && !time.Now().Before(checkModel) {
			current, err := w.discover(ctx, c, deferred)
			if err != nil {
				return err
			}
			if current == nil {
				continue
			}
			if model == nil || *current != *model {
				if err = db.Transaction(w.DB, func(tx *sql.Tx) error { return index.Reconcile(tx, current) }); err != nil {
					return err
				}
				w.Models.SetLegacyIndex(current)
				after = first
			}
			model = current
			checkModel = time.Now().Add(30 * time.Second)
		}
		applied, err := w.Refresh.ApplyNext(ctx, deferred)
		if err != nil {
			return err
		}
		if applied {
			w.Images.Wake()
			w.WakeCollections()
			after = first
			continue
		}
		// Round-robin by ordinal so a large PDF cannot starve short uploads.
		job, err := index.Next(w.Reads, model, after)
		if err != nil {
			return err
		}
		if job == nil {
			if after == first {
				if err = w.waitForWork(ctx, -1); err != nil {
					return err
				}
			}
			after = first
			continue
		}
		after = job.Cursor
		result := job.Cached
		if result.Data == nil {
			start := time.Now()
			result, err = c.Embed(indexCtx, job.Input, false)
			if err == nil {
				w.Metrics.Latency("embedding", start, false)
			}
			if indexCtx.Err() != nil {
				after = first
				continue
			}
			if err != nil {
				log.Printf("Embedding failed for %d/%d: %v", job.ID, job.Ordinal, err)
				if err = w.waitForWork(ctx, 3*time.Second); err != nil {
					return err
				}
				continue
			}
			if !model.Matches(result) {
				checkModel = time.Time{}
				log.Print("Embedding model changed, verifying configuration")
				if err = w.waitForWork(ctx, time.Second); err != nil {
					return err
				}
				continue
			}
		}
		err = db.Transaction(w.DB, func(tx *sql.Tx) error {
			_, current, _ := w.Models.IndexingState()
			if current == nil || *current != *model {
				return nil
			}
			return job.Store(tx, result)
		})
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}
