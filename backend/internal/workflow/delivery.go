package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yuxincs/loom/backend/internal/db"
)

// The event is an upload snapshot. Never serialize a live document here.
type uploadedDocument struct {
	ID    int64  `json:"id"`
	MIME  string `json:"mime"`
	Pages int    `json:"pages"`
}

type event struct {
	ID         string           `json:"id"`
	Type       string           `json:"type"`
	OccurredAt time.Time        `json:"occurred_at"`
	WorkflowID int64            `json:"workflow_id"`
	Document   uploadedDocument `json:"document"`
}

// EnqueueUpload runs inside the fresh upload's transaction. No receiver can
// see the event until both the file reservation and document row commit.
func (s *Store) EnqueueUpload(tx *sql.Tx, id int64, mime string, pages int) error {
	ids, err := db.Column[int64](tx, "SELECT id FROM workflows WHERE enabled AND available AND trigger_kind=? ORDER BY id", DocumentUploaded)
	if err != nil {
		return err
	}
	e := event{Type: DocumentUploaded, OccurredAt: time.Now().UTC(), Document: uploadedDocument{ID: id, MIME: mime, Pages: pages}}
	for _, w := range ids {
		key, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		e.ID, e.WorkflowID = key.String(), w
		body, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO workflow_deliveries(id,workflow_id,document_id,payload,retry_at)
			VALUES(?,?,?,?,?)`, e.ID, w, id, body, e.OccurredAt.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Wake() { s.wake.Notify() }

// One dispatcher owns the in-flight set. Saving a rule or committing an
// upload wakes it, including when the library started with no destinations.
func (s *Store) Start(ctx context.Context, jobs *sync.WaitGroup) {
	jobs.Go(func() { s.run(ctx) })
}

func (s *Store) run(ctx context.Context) {
	var requests sync.WaitGroup
	defer requests.Wait()
	done := make(chan int64)
	active := map[int64]bool{}
	for ctx.Err() == nil {
		ready, next, err := s.due(ctx, active)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("Workflow queue error: %v", err)
			next = time.After(5 * time.Second)
		}
		for _, id := range ready {
			active[id] = true
			requests.Go(func() {
				if err := s.deliverNext(ctx, id); err != nil && ctx.Err() == nil {
					log.Printf("Workflow %d delivery error: %v", id, err)
					select {
					case <-ctx.Done():
						return
					case <-time.After(5 * time.Second):
					}
				}
				select {
				case done <- id:
				case <-ctx.Done():
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case id := <-done:
			delete(active, id)
		case <-s.wake:
		case <-next:
		}
	}
}

// Dispatch at most one request per workflow. Only the earliest outstanding
// retry needs a timer, and idle libraries wait exclusively on notifications.
func (s *Store) due(ctx context.Context, active map[int64]bool) ([]int64, <-chan time.Time, error) {
	// Use the (workflow_id, retry_at) index to read just the first deadline
	// per workflow, even with a large backlog after an outage.
	rows, err := s.reads.QueryContext(ctx, `SELECT w.id,
		(SELECT min(retry_at) FROM workflow_deliveries WHERE workflow_id=w.id) AS due
		FROM workflows w WHERE w.enabled AND w.available AND w.action_kind=? ORDER BY due`, Webhook)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ready []int64
	for rows.Next() {
		var id int64
		var due sql.NullInt64
		if err := rows.Scan(&id, &due); err != nil {
			return nil, nil, err
		}
		if !due.Valid || active[id] {
			continue
		}
		if delay := time.Until(time.UnixMilli(due.Int64)); delay > 0 {
			return ready, time.After(delay), nil
		}
		ready = append(ready, id)
	}
	return ready, nil, rows.Err()
}

var retryDelays = [...]time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// Read the event and its current, bound receiver in one SQLite snapshot.
// A crash before acknowledgment replays the same ID and bytes.
func (s *Store) deliverNext(ctx context.Context, workflowID int64) error {
	var id, kind string
	var body []byte
	var dest binding
	var attempts int
	err := s.reads.QueryRowContext(ctx, `SELECT d.id,d.payload,d.attempts,w.trigger_kind,w.target,w.target_hash,h.configuration
		FROM workflow_deliveries d JOIN workflows w ON w.id=d.workflow_id
		JOIN workflow_webhooks h ON h.workflow_id=w.id
		WHERE d.workflow_id=? AND d.retry_at<=? AND w.available AND w.enabled AND w.action_kind=?
		ORDER BY d.retry_at,d.rowid LIMIT 1`, workflowID, time.Now().UnixMilli(), Webhook).
		Scan(&id, &body, &attempts, &kind, &dest.ref, &dest.hash, &dest.config)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	target, err := s.resolve(dest)
	if err != nil {
		return err
	}

	// The read is complete. Never hold a transaction or a connection during I/O.
	status := target.Post(ctx, kind, id, body)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if status.Accepted() {
		return s.acknowledge(ctx, id, workflowID)
	}
	var retryAt *int64
	if status.Retryable() && attempts < len(retryDelays) {
		next := time.Now().Add(retryDelays[attempts]).UnixMilli()
		retryAt = &next
	}
	_, err = s.write.ExecContext(ctx, "UPDATE workflow_deliveries SET attempts=attempts+1,retry_at=? WHERE id=?", retryAt, id)
	if err == nil {
		log.Printf("Workflow %d delivery failed (status %d, attempt %d, retry=%t)", workflowID, status, attempts+1, retryAt != nil)
	}
	return err
}

func (s *Store) acknowledge(ctx context.Context, id string, workflowID int64) error {
	return db.TransactionContext(ctx, s.write, func(tx *sql.Tx) error {
		deleted, err := db.Changed(tx.Exec("DELETE FROM workflow_deliveries WHERE id=?", id))
		if err != nil || !deleted {
			// A retarget or deletion may already have retired this delivery.
			return err
		}
		_, err = tx.Exec("UPDATE workflows SET last_delivered_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339), workflowID)
		return err
	})
}
