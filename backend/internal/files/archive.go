package files

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"syscall"

	"github.com/yuxincs/loom/backend/internal/db"
	"golang.org/x/sys/unix"
)

type archiveSource struct {
	id         int64
	path, mime string
	edited     bool
}

// Adopt external originals under the startup library lock. Each copy is its
// own checkpoint. The external source is never renamed, chmodded or removed.
func (store *Store) adoptOriginals() error {
	originals := filepath.Join(store.dir, "originals")
	revisions := filepath.Join(store.dir, "revisions")
	dir, err := OpenAt(unix.AT_FDCWD, originals, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	var after int64
	for {
		rows, err := store.write.Query(`SELECT d.id,coalesce(e.original_path,d.path),d.mime,e.document_id IS NOT NULL
			FROM documents d LEFT JOIN edited_documents e ON e.document_id=d.id
			WHERE d.id>? ORDER BY d.id LIMIT 256`, after)
		if err != nil {
			return err
		}
		var batch []archiveSource
		for rows.Next() {
			var s archiveSource
			if err := rows.Scan(&s.id, &s.path, &s.mime, &s.edited); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, s)
		}
		if err := rows.Err(); err != nil || len(batch) == 0 {
			return err
		}
		for _, s := range batch {
			after = s.id
			parent := filepath.Dir(s.path)
			if s.path == "" || parent == revisions {
				continue
			}
			owned := parent == originals
			if owned && store.ManagedName(s.path) == "" {
				continue
			}
			if err := store.archiveOriginal(s, owned); err != nil {
				return fmt.Errorf("archiving original for document %d: %w", s.id, err)
			}
		}
	}
}

func (s archiveSource) remember(q db.Querier) error {
	_, err := q.Exec(`INSERT INTO imported_documents(source_path,document_id) VALUES(?,?)
		ON CONFLICT(source_path) DO NOTHING`, s.path, s.id)
	return err
}

func (store *Store) archiveOriginal(s archiveSource, owned bool) (err error) {
	in, err := OpenAt(unix.AT_FDCWD, s.path, false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) &&
			!errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
			return err
		}
		// Preserve the import identity even if a source is temporarily offline.
		log.Printf("Original unavailable for document %d", s.id)
		if !owned {
			return s.remember(store.write)
		}
		return nil
	}
	defer in.Close()
	before, err := in.Stat()
	if err != nil {
		return err
	}
	if owned {
		if st, ok := before.Sys().(*syscall.Stat_t); ok && st.Nlink == 1 && before.Mode().Perm()&0222 != 0 {
			return in.Chmod(before.Mode().Perm() &^ 0222)
		}
		return nil
	}
	name, path, out, err := store.Reserve(Suffix(s.mime), false)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			err = errors.Join(err, store.Discard(name))
		}
	}()
	n, err := io.Copy(out, in)
	if err != nil {
		return err
	}
	after, err := in.Stat()
	if err != nil {
		return err
	}
	if n != before.Size() || n != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return errors.New("original changed during import")
	}
	if err := SyncUpload(path, out); err != nil {
		return err
	}
	return db.Transaction(store.write, func(tx *sql.Tx) error {
		stmt := `UPDATE documents SET path=? WHERE id=? AND path=?
			AND NOT EXISTS(SELECT 1 FROM edited_documents WHERE document_id=documents.id)`
		if s.edited {
			stmt = "UPDATE edited_documents SET original_path=? WHERE document_id=? AND original_path=?"
		}
		ok, err := db.Changed(tx.Exec(stmt, path, s.id, s.path))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("original changed during import")
		}
		if err := s.remember(tx); err != nil {
			return err
		}
		ok, err = db.Changed(tx.Exec("DELETE FROM pending_uploads WHERE name=?", name))
		if err == nil && !ok {
			return errors.New("archive reservation lost")
		}
		return err
	})
}

// Older libraries mixed working PDFs and original uploads. Link the new
// revision first, then swap the live path and cleanup reservation atomically.
func (store *Store) migrateEdits() error {
	rows, err := store.write.Query(`SELECT id,path FROM documents d JOIN edited_documents e ON d.id=e.document_id
		WHERE path<>original_path`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var edits []archiveSource
	for rows.Next() {
		var s archiveSource
		if err := rows.Scan(&s.id, &s.path); err != nil {
			return err
		}
		edits = append(edits, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, s := range edits {
		if filepath.Dir(s.path) != filepath.Join(store.dir, "originals") {
			continue
		}
		if stat, err := os.Lstat(s.path); err != nil || !stat.Mode().IsRegular() {
			continue
		}
		name := store.ManagedName(s.path)
		if name == "" {
			return errors.New("invalid legacy PDF name")
		}
		key := "revisions/" + name
		path := filepath.Join(store.dir, key)
		used, err := fileExists(path)
		if err != nil {
			return err
		}
		if used {
			return errors.New("legacy revision path already occupied")
		}
		if _, err := store.write.Exec("INSERT INTO pending_uploads(name) VALUES(?)", key); err != nil {
			return err
		}
		if err := os.Link(s.path, path); err != nil {
			// An exclusive creation failure grants no ownership of this path.
			_, cleanupErr := store.write.Exec("DELETE FROM pending_uploads WHERE name=?", key)
			return errors.Join(err, cleanupErr)
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
		err = db.Transaction(store.write, func(tx *sql.Tx) error {
			ok, err := db.Changed(tx.Exec("UPDATE documents SET path=? WHERE id=? AND path=?", path, s.id, s.path))
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("edited path changed during migration")
			}
			_, err = tx.Exec("UPDATE pending_uploads SET name=? WHERE name=?", name, key)
			return err
		})
		if err != nil {
			return err
		}
		if err := store.Discard(name); err != nil {
			return err
		}
	}
	return nil
}
