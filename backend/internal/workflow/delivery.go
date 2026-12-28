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
	if len(s.targets) == 0 {
		return nil
	}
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

func (s *Store) Wake() {
	for _, dest := range s.targets {
		dest.wake.Notify()
	}
}

// Start runs one consumer per configured destination under the library lock.
// A stalled receiver cannot delay another, and uploads never spawn goroutines.
func (s *Store) Start(ctx context.Context, jobs *sync.WaitGroup) {
	for name, dest := range s.targets {
		jobs.Go(func() { s.run(ctx, name, dest) })
	}
}

// A crash after a POST but before acknowledgment replays the same ID and bytes.
func (s *Store) run(ctx context.Context, name string, dest destination) {
	for ctx.Err() == nil {
		delay, err := s.deliverNext(ctx, name, dest)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("Workflow queue error: %v", err)
			delay = 5 * time.Second
		}
		if delay != 0 && !dest.wake.Wait(ctx, delay) {
			return
		}
	}
}

var retryDelays = [...]time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

func (s *Store) deliverNext(ctx context.Context, name string, dest destination) (time.Duration, error) {
	var id, kind string
	var body []byte
	var workflowID, due int64
	var attempts int
	err := s.reads.QueryRowContext(ctx, `SELECT d.id,d.workflow_id,d.payload,d.attempts,d.retry_at,w.trigger_kind
		FROM workflow_deliveries d JOIN workflows w ON w.id=d.workflow_id
		WHERE d.retry_at IS NOT NULL AND w.available AND w.enabled
		  AND w.action_kind=? AND w.target=? AND w.target_hash=?
		ORDER BY d.retry_at,d.rowid LIMIT 1`, Webhook, name, dest.target.Binding()).Scan(&id, &workflowID, &body, &attempts, &due, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	if delay := time.Until(time.UnixMilli(due)); delay > 0 {
		return delay, nil
	}

	// The read is complete. Never hold a transaction or a connection during I/O.
	status := dest.target.Post(ctx, kind, id, body)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if status.Accepted() {
		return 0, s.acknowledge(ctx, id, workflowID)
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
	return 0, err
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
