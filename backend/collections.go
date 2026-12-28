package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

func queueDocument(tx *sql.Tx, id int64) error {
	if _, err := tx.Exec("DELETE FROM collection_jobs WHERE document_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM collection_members WHERE document_id=? AND source='automatic'", id); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO collection_jobs(collection_id,document_id)
        SELECT id,?1 FROM collections c WHERE description IS NOT NULL AND NOT EXISTS
        (SELECT 1 FROM collection_members WHERE collection_id=c.id AND document_id=?1)`, id)
	return err
}

func collectionIDs(ctx context.Context, q dbtx, doc int64) ([]int64, error) {
	return columnContext[int64](ctx, q, `SELECT collection_id FROM collection_members
        WHERE document_id=? AND source<>'excluded' ORDER BY collection_id`, doc)
}

type collection struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	Count       int     `json:"count"`
	Pending     int     `json:"pending"`
}

type scanner interface{ Scan(...any) error }

func (c *collection) scan(row scanner) error {
	return row.Scan(&c.ID, &c.Name, &c.Description, &c.Count, &c.Pending)
}

func (a *app) collections(w http.ResponseWriter, r *http.Request) error {
	rows, err := a.reads.QueryContext(r.Context(), "SELECT * FROM collection_summary ORDER BY name COLLATE NOCASE,id")
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []collection{}
	for rows.Next() {
		var item collection
		if err = item.scan(rows); err != nil {
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return writeJSON(w, 200, map[string]any{"collections": items})
}

func missingCollection() error { return fail(404, "Collection not found") }

func resetMatches(tx *sql.Tx, id int64, smart bool) error {
	if _, err := tx.Exec("DELETE FROM collection_jobs WHERE collection_id=?", id); err != nil {
		return err
	}
	if smart {
		if _, err := tx.Exec("DELETE FROM collection_members WHERE collection_id=? AND source='automatic'", id); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO collection_jobs(collection_id,document_id)
            SELECT ?1,id FROM documents d WHERE status='ready' AND NOT EXISTS
            (SELECT 1 FROM collection_members WHERE collection_id=?1 AND document_id=d.id)`, id)
		return err
	}
	if _, err := tx.Exec("DELETE FROM collection_members WHERE collection_id=? AND source='excluded'", id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE collection_members SET source='manual' WHERE collection_id=? AND source='automatic'", id)
	return err
}

func (a *app) saveCollection(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if err := decodeJSON(r, &input, true); err != nil || input.Name == nil {
		return bad("Expected a collection name and optional description")
	}
	name := strings.TrimSpace(*input.Name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsRune(name, 0) {
		return bad("Use a collection name of 1 to 100 characters")
	}
	var description sql.NullString
	if input.Description != nil {
		s := strings.TrimSpace(*input.Description)
		if utf8.RuneCountInString(s) > 1500 || strings.ContainsRune(s, 0) {
			return bad("Use a description of at most 1500 characters")
		}
		description = sql.NullString{String: s, Valid: s != ""}
	}
	var id sql.NullInt64
	status := 201
	if r.Method == http.MethodPut {
		value, err := pathID(r)
		if err != nil {
			return err
		}
		id = sql.NullInt64{Int64: value, Valid: true}
		status = 200
	}
	var item collection
	var old sql.NullString
	err := transaction(a.db, func(tx *sql.Tx) error {
		if id.Valid {
			err := tx.QueryRow("SELECT description FROM collections WHERE id=?", id).Scan(&old)
			if errors.Is(err, sql.ErrNoRows) {
				return missingCollection()
			}
			if err != nil {
				return err
			}
		}
		conflict, err := exists(tx, "SELECT 1 FROM collections WHERE name=? AND id IS NOT ?", name, id)
		if err != nil {
			return err
		}
		if conflict {
			return fail(409, "That collection name is already in use")
		}
		key := id.Int64
		if id.Valid {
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
		return err
	}
	if old != description {
		notify(a.collectionWake)
	}
	return writeJSON(w, status, item)
}

func (a *app) deleteCollection(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	ok, err := changed(a.db.Exec("DELETE FROM collections WHERE id=?", id))
	if err != nil {
		return err
	}
	if !ok {
		return missingCollection()
	}
	w.WriteHeader(204)
	return nil
}

func (a *app) membership(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	doc, err := strconv.ParseInt(r.PathValue("documentId"), 10, 64)
	if err != nil {
		return bad("Invalid ID")
	}
	err = transaction(a.db, func(tx *sql.Tx) error {
		var smart bool
		err := tx.QueryRow("SELECT description IS NOT NULL FROM collections WHERE id=?", id).Scan(&smart)
		if errors.Is(err, sql.ErrNoRows) {
			return missingCollection()
		}
		if err != nil {
			return err
		}
		known, err := exists(tx, "SELECT 1 FROM documents WHERE id=?", doc)
		if err != nil {
			return err
		}
		if !known {
			return missing()
		}
		if _, err = tx.Exec("DELETE FROM collection_jobs WHERE collection_id=? AND document_id=?", id, doc); err != nil {
			return err
		}
		if r.Method == http.MethodDelete && !smart {
			_, err = tx.Exec("DELETE FROM collection_members WHERE collection_id=? AND document_id=?", id, doc)
		} else {
			source := "manual"
			if r.Method == http.MethodDelete {
				source = "excluded"
			}
			_, err = tx.Exec(`INSERT INTO collection_members(collection_id,document_id,source) VALUES(?,?,?)
                ON CONFLICT(collection_id,document_id) DO UPDATE SET source=excluded.source`, id, doc, source)
		}
		return err
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
