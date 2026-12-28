// Package settings coordinates persisted model selections and active worker snapshots.
package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/index"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/vector"
)

// Manager publishes a single model snapshot to concurrent requests and jobs.
// A model change only cancels work that depends on that model.
type Manager struct {
	mu                   sync.RWMutex
	root                 context.Context
	defaults, active     *inference.Client
	saved                inference.Overrides
	indexModel           *vector.Model
	indexing, matching   context.Context
	stopIndex, stopMatch context.CancelFunc
}

// New loads deployment defaults before the library is opened. The library
// cancels root at shutdown to stop outstanding inference work.
func New(root context.Context) (*Manager, error) {
	defaults, err := inference.Load()
	if err != nil {
		return nil, err
	}
	m := &Manager{
		root: root, defaults: defaults, active: defaults,
		indexModel: defaults.ConfiguredModel(),
	}
	m.indexing, m.stopIndex = context.WithCancel(root)
	m.matching, m.stopMatch = context.WithCancel(root)
	return m, nil
}

func (m *Manager) Client() *inference.Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active
}

func (m *Manager) IndexingState() (*inference.Client, *vector.Model, context.Context) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active, m.indexModel, m.indexing
}

func (m *Manager) MatchingState() (*inference.Client, context.Context) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active, m.matching
}

// SetLegacyIndex records or invalidates an embedding model discovered at runtime.
func (m *Manager) SetLegacyIndex(model *vector.Model) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active.LegacyEmbedding() {
		m.indexModel = model
	}
}

// Load resolves the persisted selection without changing the live client.
// This also lets a separate refresh command follow changes made by the server.
func (m *Manager) Load(q db.Querier) (*inference.Client, inference.Overrides, error) {
	var raw string
	if err := q.QueryRow("SELECT overrides FROM model_settings WHERE id=1").Scan(&raw); err != nil {
		return nil, inference.Overrides{}, err
	}
	input, err := inference.ParseOverrides([]byte(raw))
	if err != nil {
		return nil, input, errors.New("Invalid saved model settings")
	}
	c, err := m.defaults.SelectModels(input, true)
	return c, input, err
}

// Init restores the saved model selection and queues any required index
// replacements before requests and background jobs begin.
func (m *Manager) Init(write *sql.DB) error {
	var client *inference.Client
	var input inference.Overrides
	var model *vector.Model
	err := db.Transaction(write, func(tx *sql.Tx) error {
		if err := db.ExecAll(tx, db.Schema("model_settings.sql")); err != nil {
			return err
		}
		var err error
		client, input, err = m.Load(tx)
		if err != nil {
			return err
		}
		model = client.ConfiguredModel()
		if model != nil {
			return index.Reconcile(tx, model)
		}
		return nil
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.active, m.saved, m.indexModel = client, input, model
	m.mu.Unlock()
	return nil
}

func (m *Manager) View() map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active.Settings(m.saved)
}

// Update commits the selection and affected queues together. The returned
// snapshot describes this commit even if another edit follows immediately.
// The caller wakes the index worker on any change and the matcher on a rank change.
func (m *Manager) Update(write *sql.DB, raw []byte) (view map[string]any, updated, rankChanged bool, err error) {
	input, err := inference.ParseOverrides(raw)
	if err != nil {
		return nil, false, false, problem.New(problem.Invalid, "Invalid model settings")
	}
	candidate, err := m.defaults.SelectModels(input, false)
	if err != nil {
		return nil, false, false, problem.New(problem.Invalid, err.Error())
	}
	data, err := json.Marshal(input)
	if err != nil {
		return nil, false, false, err
	}

	tx, err := write.BeginTx(m.root, nil)
	if err != nil {
		return nil, false, false, err
	}
	defer tx.Rollback()
	updated, err = db.Changed(tx.Exec("UPDATE model_settings SET overrides=?1 WHERE id=1 AND overrides<>?1", string(data)))
	if err != nil {
		return nil, false, false, err
	}
	if !updated {
		view = m.View()
		if err = tx.Commit(); err != nil {
			return nil, false, false, err
		}
		return view, false, false, nil
	}
	previous, current, _ := m.IndexingState()
	next, rankChanged := candidate.WithPrevious(previous)
	if rankChanged {
		if err = collections.ResetProgress(tx); err != nil {
			return nil, false, false, err
		}
	}
	target := next.ConfiguredModel()
	reindex := target != nil && (current == nil || *target != *current)
	if reindex {
		if err = index.Reconcile(tx, target); err != nil {
			return nil, false, false, err
		}
	}

	// The write transaction serializes publishers. Acquire the lock only
	// after the database work so readers cannot observe half of the change.
	m.mu.Lock()
	if err = tx.Commit(); err != nil {
		m.mu.Unlock()
		return nil, false, false, err
	}
	if reindex || previous.EmbeddingModel() != next.EmbeddingModel() {
		m.stopIndex()
		m.indexing, m.stopIndex = context.WithCancel(m.root)
	}
	if rankChanged {
		m.stopMatch()
		m.matching, m.stopMatch = context.WithCancel(m.root)
	}
	if target != nil {
		m.indexModel = target
	}
	m.active, m.saved = next, input
	m.mu.Unlock()
	return next.Settings(input), true, rankChanged, nil
}
