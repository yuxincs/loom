// Package db opens the Loom SQLite database and provides transaction and query helpers.
package db

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema/*.sql schema/*/*.sql
var schemas embed.FS

// IsError distinguishes database failures from invalid input during processing.
func IsError(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e)
}

// BusyOrInterrupted checks the primary SQLite code, including extended errors.
func BusyOrInterrupted(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code() & 255 {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_INTERRUPT:
		return true
	}
	return false
}

func Schema(name string) string {
	b, err := schemas.ReadFile("schema/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type Querier interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Open(dir string, write bool) (*sql.DB, error) {
	uri := url.URL{Scheme: "file", Path: filepath.Join(dir, "loom.sqlite")}
	q := url.Values{}
	timeout := 150
	if write {
		timeout = 10000
		q.Set("_txlock", "immediate")
	}
	// Apply these to every connection, including replacement connections.
	for _, pragma := range []string{fmt.Sprintf("busy_timeout(%d)", timeout), "foreign_keys(ON)", "synchronous(FULL)", "fullfsync(ON)"} {
		q.Add("_pragma", pragma)
	}
	uri.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(12)
	db.SetMaxIdleConns(4)
	// Reuse connections across a burst, then release idle WAL handles so
	// an offline operation can take the library's exclusive SQLite lock.
	db.SetConnMaxIdleTime(time.Second)
	return db, nil
}

func Transaction(db *sql.DB, fn func(*sql.Tx) error) error {
	return TransactionContext(context.Background(), db, fn)
}

func TransactionContext(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func Exists(q Querier, stmt string, args ...any) (bool, error) {
	var yes bool
	err := q.QueryRow("SELECT EXISTS("+stmt+")", args...).Scan(&yes)
	return yes, err
}

func HasColumn(q Querier, table, column string) (bool, error) {
	return Exists(q, "SELECT 1 FROM pragma_table_info(?) WHERE name=?", table, column)
}

func HasTable(q Querier, name string) (bool, error) {
	return Exists(q, "SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", name)
}

func NullableJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	if string(b) == "[]" || string(b) == "null" {
		return nil
	}
	return string(b)
}

func Changed(r sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

// RequireChange distinguishes a missing or stale row from a database failure.
func RequireChange(q Querier, missing error, stmt string, args ...any) error {
	changed, err := Changed(q.Exec(stmt, args...))
	if err == nil && !changed {
		return missing
	}
	return err
}

func ExecAll(q Querier, sqls ...string) error {
	for _, s := range sqls {
		if _, err := q.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

func Column[T any](q Querier, stmt string, args ...any) ([]T, error) {
	return ColumnContext[T](context.Background(), q, stmt, args...)
}

func ColumnContext[T any](ctx context.Context, q Querier, stmt string, args ...any) ([]T, error) {
	return SelectContext(ctx, q, func(row Scanner) (T, error) {
		var v T
		err := row.Scan(&v)
		return v, err
	}, stmt, args...)
}

// Scanner lets the same decoder read a single row or an item in a list.
type Scanner interface{ Scan(...any) error }

func Select[T any](q Querier, scan func(Scanner) (T, error), stmt string, args ...any) ([]T, error) {
	return SelectContext(context.Background(), q, scan, stmt, args...)
}

// SelectContext collects a list in query order and closes the cursor before
// returning. Empty lists must serialize as [] in the client API.
func SelectContext[T any](ctx context.Context, q Querier, scan func(Scanner) (T, error), stmt string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
