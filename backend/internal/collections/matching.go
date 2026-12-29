package collections

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/inference"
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

type passage struct {
	ordinal int
	input   string
}

func scanPassage(row db.Scanner) (passage, error) {
	var p passage
	err := row.Scan(&p.ordinal, &p.input)
	return p, err
}

func (s *Store) nextMatches(ctx context.Context, after int64) (*matchBatch, error) {
	var batch matchBatch
	err := db.TransactionContext(ctx, s.reads, func(tx *sql.Tx) error {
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
			// Read one extra passage to checkpoint the first unscored ordinal.
			passages, err := db.Select(tx, scanPassage, `SELECT ordinal,context||text FROM document_chunks
                WHERE document_id=? AND ordinal>=? ORDER BY ordinal LIMIT ?`, doc, first, matchBatchSize-j.start+1)
			if err != nil {
				return err
			}
			for _, p := range passages {
				if len(batch.inputs) == matchBatchSize {
					j.next = &p.ordinal
					break
				}
				batch.inputs = append(batch.inputs, p.input)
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

type matcher struct {
	store    *Store
	snapshot func() (*inference.Client, context.Context)
	latency  func(string, time.Time, bool)
	after    int64
}

// Check the snapshot again inside the write transaction. A settings change
// invalidates in-flight scores even when a job ID remains the same.
func (m *matcher) advance(ctx context.Context, c *inference.Client) (bool, error) {
	batch, err := m.store.nextMatches(ctx, m.after)
	if err != nil {
		return false, err
	}
	if batch == nil {
		rescan := m.after != 0
		m.after = 0
		return rescan, nil
	}
	m.after = batch.jobs[len(batch.jobs)-1].id
	var scores []float64
	if len(batch.inputs) > 0 {
		start := time.Now()
		request, cancel := context.WithTimeout(ctx, 60*time.Second)
		scores, err = c.Scores(request, batch.description, batch.inputs)
		cancel()
		if err != nil {
			return false, err
		}
		m.latency("rerank", start, false)
	}
	return true, db.TransactionContext(ctx, m.store.write, func(tx *sql.Tx) error {
		_, current := m.snapshot()
		if current != ctx {
			return nil
		}
		return batch.apply(tx, scores)
	})
}

// Wake tells the matcher to recheck the database after a commit.
func (s *Store) Wake() { s.wake.Notify() }

// Worker compares queued passages against a collection description until
// shutdown. Each model snapshot supplies its own cancellation context.
func (s *Store) Worker(
	ctx context.Context,
	snapshot func() (*inference.Client, context.Context),
	latency func(string, time.Time, bool),
) {
	m := matcher{store: s, snapshot: snapshot, latency: latency}
	delay := 2 * time.Second
	for ctx.Err() == nil {
		c, matching := snapshot()
		if !c.RerankEnabled() {
			m.after = 0
			s.wake.Wait(ctx, -1)
			continue
		}
		advanced, err := m.advance(matching, c)
		switch {
		case matching.Err() != nil:
			m.after = 0
			delay = 2 * time.Second
		case err != nil:
			log.Printf("Collection matching deferred: %v", err)
			s.wake.Wait(ctx, delay)
			delay = min(delay*2, time.Minute)
		case !advanced:
			delay = 2 * time.Second
			s.wake.Wait(ctx, -1)
		}
	}
}
