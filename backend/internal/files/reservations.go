package files

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/yuxincs/loom/backend/internal/db"
)

func (store *Store) initUploads() error {
	err := db.Transaction(store.write, func(tx *sql.Tx) error {
		exists, err := db.HasTable(tx, "upload_receipts")
		if err != nil {
			return err
		}
		current, err := db.HasColumn(tx, "upload_receipts", "duplicate")
		if err != nil {
			return err
		}
		migrate := exists && !current
		if migrate {
			if err = db.ExecAll(tx, "ALTER TABLE upload_receipts RENAME TO old_upload_receipts"); err != nil {
				return err
			}
		}
		if err = db.ExecAll(tx, db.Schema("upload_receipts.sql")); err != nil {
			return err
		}
		if migrate {
			err = db.ExecAll(tx, `INSERT INTO upload_receipts(device_id,key_hash,payload_hash,document_id)
                SELECT device_id,key_hash,payload_hash,document_id FROM old_upload_receipts;
                DROP TABLE old_upload_receipts;`)
			if err != nil {
				return err
			}
		}
		return db.ExecAll(tx, "CREATE INDEX IF NOT EXISTS receipts_document ON upload_receipts(document_id)")
	})
	if err != nil {
		return err
	}
	names, err := db.Column[string](store.write, "SELECT name FROM pending_uploads")
	if err != nil {
		return err
	}
	for _, name := range names {
		if err = store.Discard(name); err != nil {
			return err
		}
	}
	return nil
}

// ManagedName returns a reservation key only for canonical paths owned by this store.
func (store *Store) ManagedName(path string) string {
	name := filepath.Base(path)
	ext := filepath.Ext(name)
	switch ext {
	case ".png", ".jpg", ".pdf", ".heic", ".heif", ".csv", ".bin":
	default:
		return ""
	}
	stem := strings.TrimSuffix(name, ext)
	id, err := uuid.Parse(stem)
	if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != stem {
		return ""
	}
	switch path {
	case filepath.Join(store.dir, "originals", name):
		return name
	case filepath.Join(store.dir, "revisions", name):
		return "revisions/" + name
	}
	return ""
}

func (store *Store) unlinkUpload(q db.Querier, path string) error {
	if store.ManagedName(path) == "" {
		return nil
	}
	owned, err := db.Exists(q, `SELECT 1 FROM documents WHERE path=?1 UNION ALL
        SELECT 1 FROM edited_documents WHERE original_path=?1`, path)
	if err != nil || owned {
		return err
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// Discard retires a pending upload without unlinking a referenced file.
func (store *Store) Discard(name string) error {
	return db.Transaction(store.write, func(tx *sql.Tx) error {
		pending, err := db.Changed(tx.Exec("DELETE FROM pending_uploads WHERE name=?", name))
		if err != nil || !pending {
			return err
		}
		path := filepath.Join(store.dir, "originals", name)
		if strings.HasPrefix(name, "revisions/") {
			path = filepath.Join(store.dir, name)
		}
		if name == "" || store.ManagedName(path) != name {
			return nil
		}
		return store.unlinkUpload(tx, path)
	})
}

// Reserve commits a reservation before creating the file. The publishing
// transaction takes ownership by removing the reservation and inserting its row.
func (store *Store) Reserve(suffix string, revision bool) (name, path string, file *os.File, err error) {
	folder := "originals"
	if revision {
		folder = "revisions"
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return
	}
	path = filepath.Join(store.dir, folder, id.String()+"."+suffix)
	name = store.ManagedName(path)
	if name == "" {
		err = errors.New("Invalid file reservation")
		return
	}
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		err = errors.New("Original name already in use")
		return
	}
	if _, err = store.write.Exec("INSERT INTO pending_uploads(name) VALUES(?)", name); err != nil {
		return
	}
	file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_, cleanup := store.write.Exec("DELETE FROM pending_uploads WHERE name=?", name)
		err = errors.Join(err, cleanup)
	}
	return
}

// SyncUpload seals and syncs the file, then closes it and syncs its directory.
func SyncUpload(path string, f *os.File) error {
	err := f.Chmod(0400)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}
