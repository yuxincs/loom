package workflow

import (
	"bytes"
	"database/sql"
	"errors"
	"log"

	"github.com/google/uuid"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/webhook"
)

// Each workflow owns its encrypted receiver. The reference lets clients
// keep a receiver without retrieving or resubmitting its credentials.
type binding struct {
	ref    string
	hash   []byte
	config []byte
}

func (s *Store) resolve(b binding) (webhook.Target, error) {
	target, err := s.vault.Open(b.ref, b.config)
	if err != nil || !bytes.Equal(b.hash, target.Binding()) {
		return webhook.Target{}, errors.New("Webhook destination unavailable")
	}
	return target, nil
}

// Hold deliveries for workflows without a saved receiver or a usable key.
func (s *Store) refreshBindings(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT w.id,w.target,w.target_hash,h.configuration,w.available
		FROM workflows w LEFT JOIN workflow_webhooks h ON h.workflow_id=w.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	changes := map[int64]bool{}
	for rows.Next() {
		var id int64
		var b binding
		var available bool
		if err := rows.Scan(&id, &b.ref, &b.hash, &b.config, &available); err != nil {
			return err
		}
		ready := b.config != nil
		if ready {
			if _, err := s.resolve(b); err != nil {
				log.Printf("Workflow %d unavailable. Check webhook.key and its permissions", id)
				ready = false
			}
		}
		if ready != available {
			changes[id] = ready
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, available := range changes {
		if _, err := tx.Exec("UPDATE workflows SET available=? WHERE id=?", available, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) bind(tx *sql.Tx, action Action, old binding) (binding, error) {
	var target webhook.Target
	var err error
	ref := action.Target
	switch {
	case action.URL != "":
		// Never carry signing material to a replacement address.
		var secret string
		if action.Secret != nil {
			secret = *action.Secret
		}
		target, err = webhook.NewTarget(action.URL, secret)
		if err != nil {
			return binding{}, err
		}
		if old.config != nil && bytes.Equal(old.hash, target.Binding()) {
			ref = old.ref
		} else {
			key, err := uuid.NewRandom()
			if err != nil {
				return binding{}, err
			}
			ref = key.String()
		}
	case old.config != nil && ref == old.ref:
		target, err = s.resolve(old)
		if err != nil {
			return binding{}, problem.New(problem.Conflict, "Restore the webhook key before editing this destination")
		}
		if action.Secret == nil {
			return old, nil
		}
		target, err = target.WithSecret(*action.Secret)
		if err != nil {
			return binding{}, err
		}
	default:
		return binding{}, problem.New(problem.Invalid, "Enter a webhook URL or keep this workflow's current receiver")
	}
	// If a different key was restored, do not create a mixture of receivers
	// encrypted under different keys in one library.
	var saved, readable int
	err = tx.QueryRow(`SELECT count(*),count(*) FILTER (WHERE w.available)
		FROM workflow_webhooks h JOIN workflows w ON w.id=h.workflow_id`).Scan(&saved, &readable)
	if err != nil {
		return binding{}, err
	}
	if saved > 0 && readable == 0 {
		return binding{}, problem.New(problem.Unavailable, "Restore the original webhook.key and restart Loom before saving a new receiver")
	}
	config, err := s.vault.Seal(ref, target, saved == 0)
	if err != nil {
		return binding{}, problem.New(problem.Unavailable, "Cannot save this receiver. Check the library's webhook key and permissions")
	}
	return binding{ref: ref, hash: target.Binding(), config: config}, nil
}

func (b binding) persist(tx *sql.Tx, id int64) error {
	_, err := tx.Exec(`INSERT INTO workflow_webhooks(workflow_id,configuration) VALUES(?,?)
		ON CONFLICT(workflow_id) DO UPDATE SET configuration=excluded.configuration`, id, b.config)
	return err
}
