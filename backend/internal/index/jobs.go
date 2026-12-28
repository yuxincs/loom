// Package index persists document passages and manages the queue of missing
// embeddings. Workers perform model calls outside write transactions.
package index

import (
	"database/sql"
	"errors"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/vector"
)

// Reconcile queues vectors from other models for replacement. The old model
// stays attached to its vector until the validated replacement is published.
func Reconcile(tx *sql.Tx, m *vector.Model) error {
	if _, err := tx.Exec("DELETE FROM embedding_replacements"); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO embedding_replacements(ordinal,document_id)
          SELECT ordinal,document_id FROM document_chunks
          WHERE vector IS NOT NULL AND (model<>? OR length(vector)<>?)`, m.ID, 4*m.Dimensions)
	return err
}

func cached(q db.Querier, m *vector.Model, input string) (vector.Value, error) {
	var v vector.Value
	err := q.QueryRow(`SELECT vector FROM document_chunks
        WHERE vector IS NOT NULL AND substr(context||text,-64)=substr(?1,-64)
          AND context||text=?1 AND model=?2 AND length(vector)=?3
        UNION ALL SELECT vector FROM previous_chunks
        WHERE substr(context||text,-64)=substr(?1,-64)
          AND context||text=?1 AND model=?2 AND length(vector)=?3
        LIMIT 1`, input, m.ID, m.Dimensions*4).Scan(&v.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	v.ID = m.ID
	return v, err
}

// Cursor orders work by passage number first so large documents cannot starve short ones.
type Cursor struct{ Ordinal, ID int64 }

// Job binds the exact embedding input to its document and original ordinal.
type Job struct {
	Cursor
	Input  string
	Cached vector.Value
}

// Next returns the next pending job after the cursor, or nil when exhausted.
// Cached.Data is non-nil if an identical model input already has a vector.
func Next(q db.Querier, m *vector.Model, after Cursor) (*Job, error) {
	var job Job
	err := q.QueryRow(`SELECT ordinal,document_id,context||text FROM document_chunks
        WHERE (ordinal,document_id)=(
          SELECT ordinal,document_id FROM pending_embeddings
          WHERE (ordinal,document_id)>(?,?)
          ORDER BY ordinal,document_id LIMIT 1)`, after.Ordinal, after.ID).Scan(&job.Ordinal, &job.ID, &job.Input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	job.Cached, err = cached(q, m, job.Input)
	return &job, err
}

// Store accepts a moved passage only when its complete input still matches.
func (j *Job) Store(tx *sql.Tx, v vector.Value) error {
	const update = `UPDATE document_chunks SET model=?,vector=?
        WHERE document_id=? AND context||text=?
          AND (vector IS NULL OR (ordinal,document_id) IN embedding_replacements)`
	ok, err := db.Changed(tx.Exec(update+" AND ordinal=?", v.ID, v.Data, j.ID, j.Input, j.Ordinal))
	if err == nil && !ok {
		ok, err = db.Changed(tx.Exec(update, v.ID, v.Data, j.ID, j.Input))
	}
	if err != nil || !ok {
		return err
	}
	return finishChunks(tx, j.ID)
}
