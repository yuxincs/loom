// Package workflow matches committed library events to configured actions and
// owns their durable delivery queue.
package workflow

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/webhook"
	"github.com/yuxincs/loom/backend/internal/worker"
)

const (
	DocumentUploaded = "document.uploaded"
	Webhook          = "webhook"
)

type Action struct {
	Type   string `json:"type"`
	Target string `json:"target"`

	// Only accepted on writes. A nil secret keeps the current key when
	// editing by reference, while an explicit empty string removes it.
	URL    string  `json:"-"`
	Secret *string `json:"-"`
}

type Definition struct {
	Name    string `json:"name"`
	Trigger string `json:"trigger"`
	Action  Action `json:"action"`
	Enabled bool   `json:"enabled"`
}

type Workflow struct {
	ID int64 `json:"id"`
	Definition
	Webhook         *webhook.Summary `json:"webhook,omitempty"`
	Available       bool             `json:"available"`
	Pending         int              `json:"pending"`
	Failed          int              `json:"failed"`
	LastDeliveredAt *string          `json:"last_delivered_at"`
}

type List struct {
	// Core 4.1 clients require this field, even with no shared receivers.
	Targets   []string   `json:"webhook_targets"`
	Workflows []Workflow `json:"workflows"`
}

type Store struct {
	write, reads *sql.DB
	vault        *webhook.Vault
	wake         worker.Signal
}

func New(dir string, write, reads *sql.DB) *Store {
	return &Store{write: write, reads: reads, vault: webhook.NewVault(dir), wake: worker.NewSignal()}
}

// Init refreshes availability under the exclusive library lock before delivery starts.
func (s *Store) Init() error {
	return db.Transaction(s.write, func(tx *sql.Tx) error {
		if err := db.ExecAll(tx, db.Schema("workflows.sql")); err != nil {
			return err
		}
		return s.refreshBindings(tx)
	})
}

const summary = `SELECT id,name,trigger_kind,action_kind,target,enabled,available,last_delivered_at,
    (SELECT count(*) FROM workflow_deliveries WHERE workflow_id=w.id AND retry_at IS NOT NULL),
    (SELECT count(*) FROM workflow_deliveries WHERE workflow_id=w.id AND retry_at IS NULL),
    h.configuration FROM workflows w LEFT JOIN workflow_webhooks h ON h.workflow_id=w.id`

func (s *Store) scan(row db.Scanner) (Workflow, error) {
	var w Workflow
	var config []byte
	err := row.Scan(&w.ID, &w.Name, &w.Trigger, &w.Action.Type, &w.Action.Target, &w.Enabled, &w.Available, &w.LastDeliveredAt, &w.Pending, &w.Failed, &config)
	if err != nil || config == nil {
		return w, err
	}
	w.Webhook = &webhook.Summary{}
	if w.Available {
		target, err := s.vault.Open(w.Action.Target, config)
		if err != nil {
			return Workflow{}, err
		}
		*w.Webhook = target.Summary()
	}
	return w, nil
}

func (s *Store) List(ctx context.Context) (List, error) {
	items, err := db.SelectContext(ctx, s.reads, s.scan, summary+" ORDER BY name,id")
	return List{Targets: []string{}, Workflows: items}, err
}

var errMissing = problem.New(problem.NotFound, "Workflow not found")

// Save creates a workflow if id is nil. Pausing preserves queued events.
// Changing the action discards them so a new destination never receives old work.
func (s *Store) Save(id *int64, d Definition) (Workflow, error) {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || utf8.RuneCountInString(d.Name) > 100 || strings.IndexFunc(d.Name, unicode.IsControl) >= 0 {
		return Workflow{}, problem.New(problem.Invalid, "Use a workflow name of 1 to 100 characters")
	}
	if d.Trigger != DocumentUploaded || d.Action.Type != Webhook {
		return Workflow{}, problem.New(problem.Invalid, "Expected a webhook for document uploads")
	}
	var result Workflow
	err := db.Transaction(s.write, func(tx *sql.Tx) error {
		var key int64
		var old binding
		if id != nil {
			key = *id
			err := tx.QueryRow(`SELECT w.target,w.target_hash,h.configuration FROM workflows w
				LEFT JOIN workflow_webhooks h ON h.workflow_id=w.id WHERE w.id=?`, key).
				Scan(&old.ref, &old.hash, &old.config)
			if errors.Is(err, sql.ErrNoRows) {
				return errMissing
			}
			if err != nil {
				return err
			}
		}
		dest, err := s.bind(tx, d.Action, old)
		if err != nil {
			return err
		}
		// A 4.1 workflow has only a URL fingerprint. Preserve its queue when
		// the owner enters the same address and gets a new receiver reference.
		reset := id != nil && !bytes.Equal(old.hash, dest.hash)
		conflict, err := db.Exists(tx, `SELECT 1 FROM workflows w LEFT JOIN workflow_webhooks h ON h.workflow_id=w.id
		    WHERE w.id IS NOT ? AND (name=? OR (trigger_kind=? AND action_kind=?
		    AND target_hash=? AND h.workflow_id IS NOT NULL))`,
			id, d.Name, d.Trigger, d.Action.Type, dest.hash)
		if err != nil {
			return err
		}
		if conflict {
			return problem.New(problem.Conflict, "A workflow already uses this name or destination")
		}
		if reset {
			if _, err := tx.Exec("DELETE FROM workflow_deliveries WHERE workflow_id=?", key); err != nil {
				return err
			}
		}
		if id == nil {
			err = tx.QueryRow(`INSERT INTO workflows(name,trigger_kind,action_kind,target,target_hash,enabled,available)
			    VALUES (?,?,?,?,?,?,1) RETURNING id`, d.Name, d.Trigger, d.Action.Type, dest.ref, dest.hash, d.Enabled).Scan(&key)
		} else {
			_, err = tx.Exec(`UPDATE workflows SET name=?,trigger_kind=?,action_kind=?,target=?,target_hash=?,enabled=?,available=1,
			    last_delivered_at=CASE WHEN ? THEN NULL ELSE last_delivered_at END WHERE id=?`,
				d.Name, d.Trigger, d.Action.Type, dest.ref, dest.hash, d.Enabled, reset, key)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(old.config, dest.config) {
			if err = dest.persist(tx, key); err != nil {
				return err
			}
		}
		result, err = s.scan(tx.QueryRow(summary+" WHERE w.id=?", key))
		return err
	})
	if err == nil {
		s.Wake()
	}
	return result, err
}

func (s *Store) Delete(id int64) error {
	if err := db.RequireChange(s.write, errMissing, "DELETE FROM workflows WHERE id=?", id); err != nil {
		return err
	}
	s.Wake()
	return nil
}

// Retry re-arms failed deliveries without changing their identifiers or payloads.
func (s *Store) Retry(id int64) error {
	err := db.Transaction(s.write, func(tx *sql.Tx) error {
		var active bool
		err := tx.QueryRow("SELECT enabled AND available FROM workflows WHERE id=?", id).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			return errMissing
		}
		if err != nil {
			return err
		}
		if !active {
			return problem.New(problem.Conflict, "Enable this workflow and configure its destination before retrying")
		}
		_, err = tx.Exec("UPDATE workflow_deliveries SET attempts=0,retry_at=0 WHERE workflow_id=? AND retry_at IS NULL", id)
		return err
	})
	if err == nil {
		s.Wake()
	}
	return err
}
