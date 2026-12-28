// Package workflow matches committed library events to configured actions and
// owns their durable delivery queue.
package workflow

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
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
	Available       bool    `json:"available"`
	Pending         int     `json:"pending"`
	Failed          int     `json:"failed"`
	LastDeliveredAt *string `json:"last_delivered_at"`
}

type List struct {
	Targets   []string   `json:"webhook_targets"`
	Workflows []Workflow `json:"workflows"`
}

type destination struct {
	target webhook.Target
	wake   worker.Signal
}

type Store struct {
	write, reads *sql.DB
	targets      map[string]destination
}

func New(write, reads *sql.DB) *Store {
	return &Store{write: write, reads: reads}
}

// Init refreshes availability once under the exclusive library lock. A
// changed URL must be explicitly approved by saving the workflow again.
func (s *Store) Init(raw string) error {
	targets, err := webhook.Parse(raw)
	if err != nil {
		return err
	}
	s.targets = make(map[string]destination, len(targets))
	for name, target := range targets {
		s.targets[name] = destination{target: target, wake: worker.NewSignal()}
	}
	return db.Transaction(s.write, func(tx *sql.Tx) error {
		if err := db.ExecAll(tx, db.Schema("workflows.sql"), "UPDATE workflows SET available=0 WHERE available"); err != nil {
			return err
		}
		for name, target := range targets {
			if _, err := tx.Exec("UPDATE workflows SET available=1 WHERE action_kind=? AND target=? AND target_hash=?", Webhook, name, target.Binding()); err != nil {
				return err
			}
		}
		return nil
	})
}

const summary = `SELECT id,name,trigger_kind,action_kind,target,enabled,available,last_delivered_at,
    (SELECT count(*) FROM workflow_deliveries WHERE workflow_id=w.id AND retry_at IS NOT NULL),
    (SELECT count(*) FROM workflow_deliveries WHERE workflow_id=w.id AND retry_at IS NULL)
    FROM workflows w`

func (w *Workflow) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&w.ID, &w.Name, &w.Trigger, &w.Action.Type, &w.Action.Target, &w.Enabled, &w.Available, &w.LastDeliveredAt, &w.Pending, &w.Failed)
}

func (s *Store) List(ctx context.Context) (List, error) {
	rows, err := s.reads.QueryContext(ctx, summary+" ORDER BY name,id")
	if err != nil {
		return List{}, err
	}
	defer rows.Close()
	out := List{Targets: slices.Sorted(maps.Keys(s.targets)), Workflows: []Workflow{}}
	if out.Targets == nil {
		out.Targets = []string{}
	}
	for rows.Next() {
		var w Workflow
		if err := w.scan(rows); err != nil {
			return List{}, err
		}
		out.Workflows = append(out.Workflows, w)
	}
	return out, rows.Err()
}

var errMissing = problem.New(problem.NotFound, "Workflow not found")

// Save creates a workflow if id is nil. Pausing preserves queued events.
// Changing the action discards them so a new destination never receives old work.
func (s *Store) Save(id *int64, d Definition) (Workflow, error) {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || utf8.RuneCountInString(d.Name) > 100 || strings.IndexFunc(d.Name, unicode.IsControl) >= 0 {
		return Workflow{}, problem.New(problem.Invalid, "Use a workflow name of 1 to 100 characters")
	}
	dest, ok := s.targets[d.Action.Target]
	if d.Trigger != DocumentUploaded || d.Action.Type != Webhook || !ok {
		return Workflow{}, problem.New(problem.Invalid, "Choose a configured webhook for document uploads")
	}
	var result Workflow
	err := db.Transaction(s.write, func(tx *sql.Tx) error {
		var key int64
		var reset bool
		if id != nil {
			key = *id
			err := tx.QueryRow(`SELECT NOT available OR target<>? OR action_kind<>? OR trigger_kind<>?
			    FROM workflows WHERE id=?`, d.Action.Target, d.Action.Type, d.Trigger, key).Scan(&reset)
			if errors.Is(err, sql.ErrNoRows) {
				return errMissing
			}
			if err != nil {
				return err
			}
		}
		conflict, err := db.Exists(tx, `SELECT 1 FROM workflows WHERE id IS NOT ? AND
		    (name=? OR (trigger_kind=? AND action_kind=? AND target=?))`, id, d.Name, d.Trigger, d.Action.Type, d.Action.Target)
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
			    VALUES (?,?,?,?,?,?,1) RETURNING id`, d.Name, d.Trigger, d.Action.Type, d.Action.Target, dest.target.Binding(), d.Enabled).Scan(&key)
		} else {
			_, err = tx.Exec(`UPDATE workflows SET name=?,trigger_kind=?,action_kind=?,target=?,target_hash=?,enabled=?,available=1,
			    last_delivered_at=CASE WHEN ? THEN NULL ELSE last_delivered_at END WHERE id=?`,
				d.Name, d.Trigger, d.Action.Type, d.Action.Target, dest.target.Binding(), d.Enabled, reset, key)
		}
		if err != nil {
			return err
		}
		return result.scan(tx.QueryRow(summary+" WHERE id=?", key))
	})
	if err == nil {
		s.Wake()
	}
	return result, err
}

func (s *Store) Delete(id int64) error {
	removed, err := db.Changed(s.write.Exec("DELETE FROM workflows WHERE id=?", id))
	if err != nil {
		return err
	}
	if !removed {
		return errMissing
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
