package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"log"
	"math"
	"time"
)

func (m vectorModel) matches(v storedVector) bool {
	return m.ID == v.id && len(v.data) == 4*m.Dimensions
}

// Replacements remain tickets until a validated result is published. The old
// model stays attached to its vector even if the new provider is offline.
func (m vectorModel) reconcile(tx *sql.Tx) error {
	if _, err := tx.Exec("DELETE FROM embedding_replacements"); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO embedding_replacements(ordinal,document_id)
          SELECT ordinal,document_id FROM document_chunks
          WHERE vector IS NOT NULL AND (model<>? OR length(vector)<>?)`, m.ID, 4*m.Dimensions)
	return err
}

func (m vectorModel) cached(q dbtx, input string) (storedVector, error) {
	var v storedVector
	err := q.QueryRow(`SELECT vector FROM document_chunks
        WHERE vector IS NOT NULL AND substr(context||text,-64)=substr(?1,-64)
          AND context||text=?1 AND model=?2 AND length(vector)=?3
        UNION ALL SELECT vector FROM previous_chunks
        WHERE substr(context||text,-64)=substr(?1,-64)
          AND context||text=?1 AND model=?2 AND length(vector)=?3
        LIMIT 1`, input, m.ID, m.Dimensions*4).Scan(&v.data)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	v.id = m.ID
	return v, err
}

type cursor struct{ ordinal, id int64 }
type embeddingJob struct {
	cursor
	input  string
	cached storedVector
}

func (m vectorModel) next(q dbtx, after cursor) (*embeddingJob, error) {
	var job embeddingJob
	err := q.QueryRow(`SELECT ordinal,document_id,context||text FROM document_chunks
        WHERE (ordinal,document_id)=(
          SELECT ordinal,document_id FROM pending_embeddings
          WHERE (ordinal,document_id)>(?,?)
          ORDER BY ordinal,document_id LIMIT 1)`, after.ordinal, after.id).Scan(&job.ordinal, &job.id, &job.input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	job.cached, err = m.cached(q, job.input)
	return &job, err
}

func (a *app) latency(name string, start time.Time, async bool) {
	ms := elapsedMS(start)
	save := func() {
		if err := record(a.db, name, ms); err != nil {
			log.Printf("Failed recording %s latency: %v", name, err)
		}
	}
	if async {
		a.samples.Go(save)
	} else {
		save()
	}
}

func (a *app) embed(ctx context.Context, c *provider, text string, query bool) (storedVector, error) {
	start := time.Now()
	result, err := c.embed(ctx, text, query)
	if err != nil {
		return storedVector{}, err
	}
	if query && c.embedding.legacy {
		_, index, _ := a.models.indexingState()
		if index == nil || index.ID != result.ID || index.Dimensions != len(result.Values) {
			a.models.setLegacyIndex(nil)
			notify(a.wake)
		}
	}
	a.latency("embedding", start, query)
	data := make([]byte, len(result.Values)*4)
	for i, v := range result.Values {
		binary.LittleEndian.PutUint32(data[4*i:], math.Float32bits(v))
	}
	return storedVector{result.ID, data}, nil
}
