// Package device manages local device registration and token lookup.
package device

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/db"
)

type Store struct {
	write, reads *sql.DB
}

func New(write, reads *sql.DB) *Store { return &Store{write, reads} }

// Lookup validates the token format before looking up its digest. No token
// or digest is included in a returned error.
func (s *Store) Lookup(ctx context.Context, token string) (int64, error) {
	secret, ok := strings.CutPrefix(token, "loom_")
	if !ok || len(secret) != 64 {
		return 0, nil
	}
	if _, err := hex.DecodeString(secret); err != nil {
		return 0, nil
	}
	digest := sha256.Sum256([]byte(token))
	var id int64
	err := s.reads.QueryRowContext(ctx, "SELECT id FROM device_tokens WHERE token_hash=?", digest[:]).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// Command processes local device administration commands. A new token
// is returned once and only its digest is persisted.
func (s *Store) Command(output io.Writer, args []string) error {
	if err := db.ExecAll(s.write, db.Schema("device_tokens.sql")); err != nil {
		return err
	}
	out := json.NewEncoder(output)
	switch {
	case len(args) == 2 && args[0] == "create":
		name := strings.TrimSpace(args[1])
		if n := utf8.RuneCountInString(name); n < 1 || n > 100 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return errors.New("Use a device name of 1 to 100 printable characters")
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		token := "loom_" + hex.EncodeToString(buf)
		hash := sha256.Sum256([]byte(token))
		r, err := s.write.Exec("INSERT INTO device_tokens(name,token_hash) VALUES(?,?)", name, hash[:])
		if err != nil {
			return err
		}
		id, err := r.LastInsertId()
		if err != nil {
			return err
		}
		return out.Encode(map[string]any{"id": id, "name": name, "token": token})
	case len(args) == 1 && args[0] == "list":
		rows, err := s.write.Query("SELECT id,name,created_at FROM device_tokens ORDER BY id")
		if err != nil {
			return err
		}
		defer rows.Close()
		devices := []map[string]any{}
		for rows.Next() {
			var id int64
			var name, created string
			if err = rows.Scan(&id, &name, &created); err != nil {
				return err
			}
			devices = append(devices, map[string]any{"id": id, "name": name, "created_at": created})
		}
		if err = rows.Err(); err != nil {
			return err
		}
		return out.Encode(devices)
	case len(args) == 2 && args[0] == "revoke":
		id, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return errors.New("Expected a numeric device ID")
		}
		ok, err := db.Changed(s.write.Exec("DELETE FROM device_tokens WHERE id=?", id))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("Unknown device")
		}
		return nil
	default:
		return errors.New("Usage: loom device create <name> | device list | device revoke <id>")
	}
}
