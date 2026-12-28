// Package collections manages manual membership and durable smart collection matching.
package collections

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/worker"
)

// Store owns manual and automatic collection membership for one library.
type Store struct {
	write, reads *sql.DB
	wake         worker.Signal
}

func New(write, reads *sql.DB) *Store {
	return &Store{write: write, reads: reads, wake: worker.NewSignal()}
}

// IDs returns a document's memberships in the caller's read snapshot.
func IDs(ctx context.Context, q db.Querier, doc int64) ([]int64, error) {
	return db.ColumnContext[int64](ctx, q, `SELECT collection_id FROM collection_members
        WHERE document_id=? AND source<>'excluded' ORDER BY collection_id`, doc)
}

// Summary includes visible members and the smart matches still pending.
type Summary struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	Count       int     `json:"count"`
	Pending     int     `json:"pending"`
}

type scanner interface{ Scan(...any) error }

func (c *Summary) scan(row scanner) error {
	return row.Scan(&c.ID, &c.Name, &c.Description, &c.Count, &c.Pending)
}

func (s *Store) List(ctx context.Context) ([]Summary, error) {
	rows, err := s.reads.QueryContext(ctx, "SELECT * FROM collection_summary ORDER BY name COLLATE NOCASE,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Summary{}
	for rows.Next() {
		var item Summary
		if err = item.scan(rows); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func missingCollection() error { return problem.New(problem.NotFound, "Collection not found") }

// Definition holds a normalized name and an optional smart matching rule.
type Definition struct {
	name        string
	description sql.NullString
}

// NewDefinition treats a blank description as a manual collection.
func NewDefinition(name string, description *string) (Definition, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsRune(name, 0) {
		return Definition{}, problem.New(problem.Invalid, "Use a collection name of 1 to 100 characters")
	}
	def := Definition{name: name}
	if description != nil {
		rule := strings.TrimSpace(*description)
		if utf8.RuneCountInString(rule) > 1500 || strings.ContainsRune(rule, 0) {
			return Definition{}, problem.New(problem.Invalid, "Use a description of at most 1500 characters")
		}
		def.description = sql.NullString{String: rule, Valid: rule != ""}
	}
	return def, nil
}

// Save creates a collection when id is nil. Rule changes requeue ready
// documents in the same transaction and wake the matcher after commit.
func (s *Store) Save(id *int64, def Definition) (Summary, error) {
	var item Summary
	name, description := def.name, def.description
	var old sql.NullString
	err := db.Transaction(s.write, func(tx *sql.Tx) error {
		if id != nil {
			err := tx.QueryRow("SELECT description FROM collections WHERE id=?", *id).Scan(&old)
			if errors.Is(err, sql.ErrNoRows) {
				return missingCollection()
			}
			if err != nil {
				return err
			}
		}
		conflict, err := db.Exists(tx, "SELECT 1 FROM collections WHERE name=? AND id IS NOT ?", name, id)
		if err != nil {
			return err
		}
		if conflict {
			return problem.New(problem.Conflict, "That collection name is already in use")
		}
		var key int64
		if id != nil {
			key = *id
			if _, err = tx.Exec("UPDATE collections SET name=?,description=? WHERE id=?", name, description, key); err != nil {
				return err
			}
		} else {
			result, err := tx.Exec("INSERT INTO collections(name,description) VALUES(?,?)", name, description)
			if err != nil {
				return err
			}
			key, err = result.LastInsertId()
			if err != nil {
				return err
			}
		}
		if old != description {
			if err = resetMatches(tx, key, description.Valid); err != nil {
				return err
			}
		}
		return item.scan(tx.QueryRow("SELECT * FROM collection_summary WHERE id=?", key))
	})
	if err != nil {
		return Summary{}, err
	}
	if old != description {
		s.Wake()
	}
	return item, nil
}

func (s *Store) Delete(id int64) error {
	ok, err := db.Changed(s.write.Exec("DELETE FROM collections WHERE id=?", id))
	if err != nil {
		return err
	}
	if !ok {
		return missingCollection()
	}
	return nil
}

// SetMembership cancels pending automatic work. A removal from a smart
// collection must remain an explicit exclusion across future matching.
func (s *Store) SetMembership(id, doc int64, include bool) error {
	return db.Transaction(s.write, func(tx *sql.Tx) error {
		var smart bool
		err := tx.QueryRow("SELECT description IS NOT NULL FROM collections WHERE id=?", id).Scan(&smart)
		if errors.Is(err, sql.ErrNoRows) {
			return missingCollection()
		}
		if err != nil {
			return err
		}
		known, err := db.Exists(tx, "SELECT 1 FROM documents WHERE id=?", doc)
		if err != nil {
			return err
		}
		if !known {
			return problem.ErrMissing
		}
		if _, err = tx.Exec("DELETE FROM collection_jobs WHERE collection_id=? AND document_id=?", id, doc); err != nil {
			return err
		}
		if !include && !smart {
			_, err = tx.Exec("DELETE FROM collection_members WHERE collection_id=? AND document_id=?", id, doc)
		} else {
			source := "manual"
			if !include {
				source = "excluded"
			}
			_, err = tx.Exec(`INSERT INTO collection_members(collection_id,document_id,source) VALUES(?,?,?)
                ON CONFLICT(collection_id,document_id) DO UPDATE SET source=excluded.source`, id, doc, source)
		}
		return err
	})
}
