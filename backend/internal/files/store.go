// Package files manages original uploads, edited revisions and the
// title-named copies or links published for a single document library.
package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/worker"
)

// Store coordinates filesystem changes with the library's durable SQLite queues.
type Store struct {
	dir          string
	write, reads *sql.DB
	wake         worker.Signal
	// Serialize publication per library without holding a transaction while rendering.
	publication sync.Mutex
}

func New(dir string, write, reads *sql.DB) *Store {
	return &Store{dir: dir, write: write, reads: reads, wake: worker.NewSignal()}
}

// InitSchema migrates reservations and recovers incomplete uploads before
// the library adopts external files.
func (store *Store) InitSchema() error {
	if err := store.initUploads(); err != nil {
		return err
	}
	return store.filesSchema()
}

// Revision includes corrections so downloads, previews, caches and edits
// agree on the version even when the original bytes have not changed.
func Revision(path string, corrections *string) string {
	h := sha256.New()
	h.Write([]byte(path))
	if corrections != nil {
		h.Write([]byte{0})
		h.Write([]byte(*corrections))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Suffix maps the stored MIME type to a safe extension without a leading dot.
func Suffix(mime string) string {
	switch mime {
	case "application/pdf":
		return "pdf"
	case "image/jpeg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/heic":
		return "heic"
	case "image/heif":
		return "heif"
	case "text/csv":
		return "csv"
	}
	return "bin"
}

// Corrected reports whether a stored page correction list is nonempty.
func Corrected(raw *string) bool {
	return raw != nil && *raw != "[]"
}

func outputMIME(mime string, corrections *string) string {
	if Corrected(corrections) && (mime == "image/heif" || mime == "image/heic") {
		return "image/png"
	}
	return mime
}

func (store *Store) process(ids []int64) bool {
	ok := true
	for _, id := range ids {
		if err := store.applyFile(id); err != nil {
			log.Printf("Document %d file update deferred: %v", id, err)
			ok = false
		}
	}
	return ok
}

// Finish attempts publication after a commit. The edit is already durable
// even if the worker needs to retry the filesystem operations.
func (store *Store) Finish(ids ...int64) {
	store.process(ids)
	store.Wake()
}

// Wake schedules a scan of the durable file queue.
func (store *Store) Wake() { store.wake.Notify() }

// Worker publishes pending files and retires obsolete ones until canceled.
func (store *Store) Worker(ctx context.Context) {
	for ctx.Err() == nil {
		ids, err := db.Column[int64](store.write, "SELECT document_id FROM pending_files ORDER BY retired_path IS NULL,document_id")
		delay := time.Duration(-1)
		if err != nil {
			log.Printf("Pending files will retry: %v", err)
			delay = time.Minute
		} else if !store.process(ids) {
			delay = time.Minute
		} else if len(ids) > 0 {
			continue
		}
		if !store.wake.Wait(ctx, delay) {
			return
		}
	}
}
