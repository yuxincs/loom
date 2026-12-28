package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

type modelSettings struct {
	mu                   sync.RWMutex
	root                 context.Context
	defaults, active     *provider
	saved                overrides
	index                *vectorModel
	indexing, matching   context.Context
	stopIndex, stopMatch context.CancelFunc
}

func (a *app) configureModels(ctx context.Context) error {
	defaults, err := loadProvider()
	if err != nil {
		return err
	}
	m := &a.models
	m.root, m.defaults, m.active = ctx, defaults, defaults
	m.index = defaults.configuredModel()
	m.indexing, m.stopIndex = context.WithCancel(ctx)
	m.matching, m.stopMatch = context.WithCancel(ctx)
	return nil
}

func (a *app) client() *provider {
	m := &a.models
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active
}

func (m *modelSettings) indexingState() (*provider, *vectorModel, context.Context) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active, m.index, m.indexing
}

func (m *modelSettings) matchingState() (*provider, context.Context) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active, m.matching
}

func (m *modelSettings) setLegacyIndex(index *vectorModel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active.embedding.legacy {
		m.index = index
	}
}

// A canonical round trip rejects nulls, noncanonical field names and missing
// required fields. No provider credentials can enter the persisted document.
func parseSettings(raw []byte) (overrides, error) {
	var input overrides
	invalid := errors.New("Invalid model settings")
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !utf8.Valid(raw) || d.Decode(&input) != nil {
		return input, invalid
	}
	if spec := input.Rerank; spec != nil && spec.Score != nil && *spec.Score != "logit" && *spec.Score != "probability" {
		return input, invalid
	}
	if spec := input.Embedding; spec != nil && spec.Dimensions != nil && *spec.Dimensions < 0 {
		return input, invalid
	}
	var original, normalized map[string]any
	canonical, _ := json.Marshal(input)
	if json.Unmarshal(raw, &original) != nil || json.Unmarshal(canonical, &normalized) != nil {
		return input, invalid
	}
	left, _ := json.Marshal(original)
	right, _ := json.Marshal(normalized)
	if !bytes.Equal(left, right) {
		return input, invalid
	}
	return input, nil
}

func (m *modelSettings) load(q dbtx) (*provider, overrides, error) {
	var raw string
	if err := q.QueryRow("SELECT overrides FROM model_settings WHERE id=1").Scan(&raw); err != nil {
		return nil, overrides{}, err
	}
	input, err := parseSettings([]byte(raw))
	if err != nil {
		return nil, input, errors.New("Invalid saved model settings")
	}
	c, err := m.defaults.selectModels(input, true)
	return c, input, err
}

func (a *app) initModels() error {
	return transaction(a.db, func(tx *sql.Tx) error {
		if err := execAll(tx, schema("model_settings.sql")); err != nil {
			return err
		}
		m := &a.models
		c, input, err := m.load(tx)
		if err != nil {
			return err
		}
		m.active, m.saved, m.index = c, input, c.configuredModel()
		if m.index != nil {
			return m.index.reconcile(tx)
		}
		return nil
	})
}

func (a *app) getSettings(w http.ResponseWriter, r *http.Request) error {
	m := &a.models
	m.mu.RLock()
	settings := m.active.settings(m.saved)
	m.mu.RUnlock()
	return writeJSON(w, 200, settings)
}

func (a *app) setSettings(w http.ResponseWriter, r *http.Request) error {
	var raw json.RawMessage
	if err := decodeJSON(r, &raw, false); err != nil {
		return bad("Expected model settings as JSON")
	}
	input, err := parseSettings(raw)
	if err != nil {
		return bad("Invalid model settings")
	}
	m := &a.models
	next, err := m.defaults.selectModels(input, false)
	if err != nil {
		return bad(err.Error())
	}
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}

	tx, err := a.db.BeginTx(m.root, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	updated, err := changed(tx.Exec("UPDATE model_settings SET overrides=?1 WHERE id=1 AND overrides<>?1", string(data)))
	if err != nil {
		return err
	}
	if !updated {
		m.mu.RLock()
		settings := m.active.settings(m.saved)
		m.mu.RUnlock()
		if err = tx.Commit(); err != nil {
			return err
		}
		return writeJSON(w, 200, settings)
	}
	previous, index, _ := m.indexingState()
	rankChanged := previous.rerank.model != next.rerank.model || previous.logits != next.logits
	if rankChanged {
		if _, err = tx.Exec("UPDATE collection_jobs SET next_ordinal=0 WHERE next_ordinal<>0"); err != nil {
			return err
		}
		next.smallBatches = &atomic.Bool{}
	} else {
		next.smallBatches = previous.smallBatches
	}
	target := next.configuredModel()
	reindex := target != nil && (index == nil || *target != *index)
	if reindex {
		if err = target.reconcile(tx); err != nil {
			return err
		}
	}

	// The write transaction serializes publishers. Acquire the lock only
	// after the database work so readers cannot observe half of the change.
	m.mu.Lock()
	if err = tx.Commit(); err != nil {
		m.mu.Unlock()
		return err
	}
	if reindex || previous.embedding.model != next.embedding.model {
		m.stopIndex()
		m.indexing, m.stopIndex = context.WithCancel(m.root)
	}
	if rankChanged {
		m.stopMatch()
		m.matching, m.stopMatch = context.WithCancel(m.root)
	}
	if target != nil {
		m.index = target
	}
	m.active, m.saved = next, input
	m.mu.Unlock()
	notify(a.wake)
	if rankChanged {
		notify(a.collectionWake)
	}
	return writeJSON(w, 200, next.settings(input))
}
