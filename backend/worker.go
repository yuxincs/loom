package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"time"
)

func (a *app) indexWorker(ctx context.Context) {
	for ctx.Err() == nil {
		err := a.drain(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("Index worker failed: %v", err)
		}
		if !waitFor(ctx, a.wake, 5*time.Second) {
			return
		}
		notify(a.imageCleanup)
	}
}

func (a *app) waitForWork(ctx context.Context, delay time.Duration) error {
	due, err := a.ingestDelay()
	if err != nil {
		return err
	}
	if due >= 0 && (delay < 0 || due < delay) {
		delay = due
	}
	waitFor(ctx, a.wake, delay)
	return ctx.Err()
}

func (a *app) discover(ctx context.Context, c *provider, deferred bool) (*vectorModel, error) {
	model, err := c.discover(ctx)
	if err == nil {
		return model, nil
	}
	var pending bool
	if dbErr := a.reads.QueryRow(`SELECT EXISTS(SELECT 1 FROM pending_embeddings)
        OR EXISTS(SELECT 1 FROM ocr_refresh WHERE state='staged'
            AND (NOT ? OR requested_at IS NOT NULL))`, deferred).Scan(&pending); dbErr != nil {
		return nil, dbErr
	}
	delay := time.Duration(-1)
	if pending {
		log.Printf("Indexing waiting for AI: %v", err)
		delay = 5 * time.Second
	}
	return nil, a.waitForWork(ctx, delay)
}

func (a *app) drain(ctx context.Context) error {
	_, deferred := os.LookupEnv("LOOM_DEFER_REFRESH")
	first := cursor{-1, 0}
	after := first
	var checkModel time.Time
	for ctx.Err() == nil {
		advanced, err := a.advanceIngest(ctx)
		if err != nil {
			return err
		}
		if advanced {
			after = first
			continue
		}
		c, model, indexCtx := a.models.indexingState()
		if model == nil || c.embedding.legacy && !time.Now().Before(checkModel) {
			current, err := a.discover(ctx, c, deferred)
			if err != nil {
				return err
			}
			if current == nil {
				continue
			}
			if model == nil || *current != *model {
				if err = transaction(a.db, current.reconcile); err != nil {
					return err
				}
				a.models.setLegacyIndex(current)
				after = first
			}
			model = current
			checkModel = time.Now().Add(30 * time.Second)
		}
		applied, err := a.applyNext(ctx, deferred)
		if err != nil {
			return err
		}
		if applied {
			notify(a.imageCleanup)
			notify(a.collectionWake)
			after = first
			continue
		}
		// Round-robin by ordinal so a large PDF cannot starve short uploads.
		job, err := model.next(a.reads, after)
		if err != nil {
			return err
		}
		if job == nil {
			if after == first {
				if err = a.waitForWork(ctx, -1); err != nil {
					return err
				}
			}
			after = first
			continue
		}
		after = job.cursor
		result := job.cached
		if result.data == nil {
			result, err = a.embed(indexCtx, c, job.input, false)
			if indexCtx.Err() != nil {
				after = first
				continue
			}
			if err != nil {
				log.Printf("Embedding failed for %d/%d: %v", job.id, job.ordinal, err)
				if err = a.waitForWork(ctx, 3*time.Second); err != nil {
					return err
				}
				continue
			}
			if !model.matches(result) {
				checkModel = time.Time{}
				log.Print("Embedding model changed, verifying configuration")
				if err = a.waitForWork(ctx, time.Second); err != nil {
					return err
				}
				continue
			}
		}
		err = transaction(a.db, func(tx *sql.Tx) error {
			_, current, _ := a.models.indexingState()
			if current == nil || *current != *model {
				return nil
			}
			return job.store(tx, result)
		})
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}
