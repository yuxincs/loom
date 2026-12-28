package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"time"
)

const matchBatchSize = 10
const matchCutoff = -3.75

type matchJob struct {
	id         int64
	start, end int
	next       *int
}
type matchBatch struct {
	description string
	inputs      []string
	jobs        []matchJob
}

func (a *app) nextMatches(ctx context.Context, after int64) (*matchBatch, error) {
	var batch matchBatch
	err := transactionContext(ctx, a.reads, func(tx *sql.Tx) error {
		var collection int64
		err := tx.QueryRow(`SELECT collection_id,description FROM collection_jobs j
            JOIN collections c ON c.id=j.collection_id WHERE j.id>? ORDER BY j.id LIMIT 1`, after).Scan(&collection, &batch.description)
		if err != nil {
			return err
		}
		jobs, err := tx.Query(`SELECT id,document_id,next_ordinal FROM collection_jobs
            WHERE collection_id=? AND id>? ORDER BY id LIMIT ?`, collection, after, matchBatchSize)
		if err != nil {
			return err
		}
		defer jobs.Close()
		for jobs.Next() {
			j := matchJob{start: len(batch.inputs)}
			var doc int64
			var first int
			if err = jobs.Scan(&j.id, &doc, &first); err != nil {
				return err
			}
			rows, err := tx.Query(`SELECT ordinal,context||text FROM document_chunks
                WHERE document_id=? AND ordinal>=? ORDER BY ordinal LIMIT ?`, doc, first, matchBatchSize-j.start+1)
			if err != nil {
				return err
			}
			for rows.Next() {
				var ordinal int
				var input string
				if err = rows.Scan(&ordinal, &input); err != nil {
					_ = rows.Close()
					return err
				}
				if len(batch.inputs) == matchBatchSize {
					j.next = &ordinal
					break
				}
				batch.inputs = append(batch.inputs, input)
			}
			if err = rows.Close(); err != nil {
				return err
			}
			if err = rows.Err(); err != nil {
				return err
			}
			j.end = len(batch.inputs)
			batch.jobs = append(batch.jobs, j)
			if len(batch.inputs) == matchBatchSize {
				break
			}
		}
		return jobs.Err()
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &batch, err
}

// A manual decision or new description deletes the old job. Selecting
// from its unique ID prevents a stale response from changing membership.
func (batch *matchBatch) apply(tx *sql.Tx, scores []float64) error {
	for _, job := range batch.jobs {
		matched := slices.ContainsFunc(scores[job.start:job.end], func(score float64) bool { return score > matchCutoff })
		if matched {
			if _, err := tx.Exec(`INSERT INTO collection_members(collection_id,document_id,source)
                SELECT collection_id,document_id,'automatic' FROM collection_jobs WHERE id=?`, job.id); err != nil {
				return err
			}
		} else if job.next != nil {
			if _, err := tx.Exec("UPDATE collection_jobs SET next_ordinal=? WHERE id=?", *job.next, job.id); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec("DELETE FROM collection_jobs WHERE id=?", job.id); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) advanceMatches(ctx context.Context, c *provider, after *int64) (bool, error) {
	batch, err := a.nextMatches(ctx, *after)
	if err != nil {
		return false, err
	}
	if batch == nil {
		rescan := *after != 0
		*after = 0
		return rescan, nil
	}
	*after = batch.jobs[len(batch.jobs)-1].id
	var scores []float64
	if len(batch.inputs) > 0 {
		start := time.Now()
		request, cancel := context.WithTimeout(ctx, 60*time.Second)
		scores, err = c.scores(request, batch.description, batch.inputs)
		cancel()
		if err != nil {
			return false, err
		}
		a.latency("rerank", start, false)
	}
	return true, transactionContext(ctx, a.db, func(tx *sql.Tx) error {
		_, current := a.models.matchingState()
		if current != ctx {
			return nil
		}
		return batch.apply(tx, scores)
	})
}

func (a *app) collectionWorker(ctx context.Context) {
	var after int64
	delay := 2 * time.Second
	for ctx.Err() == nil {
		c, matching := a.models.matchingState()
		if c.rerank.model == "" {
			after = 0
			waitFor(ctx, a.collectionWake, -1)
			continue
		}
		advanced, err := a.advanceMatches(matching, c, &after)
		switch {
		case matching.Err() != nil:
			after = 0
			delay = 2 * time.Second
		case err != nil:
			log.Printf("Collection matching deferred: %v", err)
			waitFor(ctx, a.collectionWake, delay)
			delay = min(delay*2, time.Minute)
		case !advanced:
			delay = 2 * time.Second
			waitFor(ctx, a.collectionWake, -1)
		}
	}
}
