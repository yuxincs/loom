package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/figure"
	"github.com/yuxincs/loom/backend/internal/files"
	"golang.org/x/sys/unix"
)

// Init migrates the hash column and installs the durable cleanup tasks.
func (s *Store) Init() error {
	return db.Transaction(s.db, func(tx *sql.Tx) error {
		hasHash, err := db.HasColumn(tx, "document_images", "sha256")
		if err != nil {
			return err
		}
		if !hasHash {
			if _, err := tx.Exec(db.Schema("images/hash.sql")); err != nil {
				return err
			}
		}
		_, err = tx.Exec(db.Schema("images/tasks.sql"))
		return err
	})
}

func verifyImage(hash string, png []byte) error {
	if len(png) < 45 || !bytes.HasPrefix(png, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")) ||
		!bytes.HasSuffix(png, []byte("\x00\x00\x00\x00IEND\xaeB\x60\x82")) || fmt.Sprintf("%x", sha256.Sum256(png)) != hash {
		return errors.New("invalid OCR PNG or SHA-256")
	}
	return nil
}

func imageDirectory(parent *os.File, name string, create bool) (*os.File, error) {
	fd := int(parent.Fd())
	if create {
		if err := unix.Mkdirat(fd, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
		// A concurrent mkdir may not have synced its parent yet.
		if err := parent.Sync(); err != nil {
			return nil, err
		}
	}
	return files.OpenAt(fd, name, true)
}

func imagesRoot(dir string, create bool) (*os.File, error) {
	root, err := files.OpenAt(unix.AT_FDCWD, dir, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return imageDirectory(root, "images", create)
}

func loadImage(dir, hash string) ([]byte, error) {
	if !figure.ValidHash(hash) {
		return nil, errors.New("invalid stored image hash")
	}
	root, err := imagesRoot(dir, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	shard, err := imageDirectory(root, hash[:1], false)
	if err != nil {
		return nil, err
	}
	defer shard.Close()
	file, err := files.OpenAt(int(shard.Fd()), hash+".png", false)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	return data, verifyImage(hash, data)
}

func lockImageShard(root *os.File, prefix string) (*os.File, error) {
	dir, err := imageDirectory(root, prefix, true)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// Batch holds one lock per image shard. Locks are acquired in lexical order
// before the first SQLite transaction to serialize checkpoints and recovery.
type Batch struct {
	hashes map[string]bool
	locks  map[string]*os.File
}

// Close releases all shard locks held by this batch.
func (b *Batch) Close() error {
	if b == nil {
		return nil
	}
	var err error
	for _, f := range b.locks {
		err = errors.Join(err, f.Close())
	}
	b.locks = nil
	b.hashes = nil
	return err
}

// StoreFigures reserves all hashes before consuming PNGs in the supplied order.
// A non-nil batch holds the shard locks even on error. Close it only after the
// caller's transaction has committed or the checkpoint has been abandoned.
func (s *Store) StoreFigures(ctx context.Context, hashes []string, next func(string) ([]byte, error)) (*Batch, error) {
	if len(hashes) == 0 {
		return nil, ctx.Err()
	}
	batch, err := s.reserve(hashes)
	if err != nil {
		return nil, err
	}
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return batch, err
		}
		data, err := next(hash)
		if err != nil {
			return batch, err
		}
		if err := batch.put(s.db, hash, data); err != nil {
			return batch, err
		}
	}
	return batch, ctx.Err()
}

func (s *Store) reserve(hashes []string) (*Batch, error) {
	b := &Batch{hashes: make(map[string]bool), locks: make(map[string]*os.File)}
	for _, hash := range hashes {
		if !figure.ValidHash(hash) {
			return nil, errors.New("invalid image hash")
		}
		b.hashes[hash] = true
	}
	if len(hashes) == 0 {
		return b, nil
	}
	root, err := imagesRoot(s.dir, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	ordered := slices.Clone(hashes)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)
	for _, hash := range ordered {
		if prefix := hash[:1]; b.locks[prefix] == nil {
			f, err := lockImageShard(root, prefix)
			if err != nil {
				return nil, errors.Join(err, b.Close())
			}
			b.locks[prefix] = f
		}
	}
	err = db.Transaction(s.db, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare("INSERT INTO pending_image_tasks(sha256) VALUES(?) ON CONFLICT DO NOTHING")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, hash := range ordered {
			if _, err := stmt.Exec(hash); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, errors.Join(err, b.Close())
	}
	return b, nil
}

func imageReferenced(q db.Querier, hash string) (bool, error) {
	return db.Exists(q, "SELECT 1 FROM document_images WHERE sha256=?", hash)
}

func (b *Batch) put(q db.Querier, hash string, png []byte) error {
	if !b.hashes[hash] {
		return errors.New("unreserved image")
	}
	if err := verifyImage(hash, png); err != nil {
		return err
	}
	dir := b.locks[hash[:1]]
	fd, name := int(dir.Fd()), hash+".png"
	existing, err := files.OpenAt(fd, name, false)
	if err == nil {
		defer existing.Close()
		stat, err := existing.Stat()
		if err != nil {
			return err
		}
		if stat.Size() == int64(len(png)) {
			h := sha256.New()
			n, err := io.Copy(h, existing)
			if err != nil {
				return err
			}
			if n == stat.Size() && fmt.Sprintf("%x", h.Sum(nil)) == hash {
				if err := existing.Sync(); err != nil {
					return err
				}
				return dir.Sync()
			}
		}
		// A previous process can leave a partial, unreferenced write.
		used, err := imageReferenced(q, hash)
		if err != nil {
			return err
		}
		if used {
			return errors.New("corrupt referenced image")
		}
		if err := unix.Unlinkat(fd, name, 0); err != nil {
			return err
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	out, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(out), name)
	if _, err = file.Write(png); err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return dir.Sync()
}

func (s *Store) reconcile(root *os.File, prefix string) error {
	if len(prefix) != 1 || !strings.Contains("0123456789abcdef", prefix) {
		return errors.New("invalid image shard")
	}
	dir, err := lockImageShard(root, prefix)
	if err != nil {
		return err
	}
	defer dir.Close()
	var failure error
	err = db.Transaction(s.db, func(tx *sql.Tx) error {
		// Re-read both references and tasks after acquiring the shard lock.
		hashes, err := db.Column[string](tx, "SELECT sha256 FROM pending_image_tasks WHERE sha256 GLOB ?", prefix+"*")
		if err != nil {
			return err
		}
		for _, hash := range hashes {
			if !figure.ValidHash(hash) {
				return errors.New("invalid pending image hash")
			}
			used, err := imageReferenced(tx, hash)
			if err != nil {
				return err
			}
			if !used {
				err := unix.Unlinkat(int(dir.Fd()), hash+".png", 0)
				if err != nil && !errors.Is(err, unix.ENOENT) {
					failure = err
					continue
				}
			}
			if _, err := tx.Exec("DELETE FROM pending_image_tasks WHERE sha256=?", hash); err != nil {
				return err
			}
		}
		// No task deletion commits until the directory is durable, even when
		// an earlier process already unlinked the image.
		return dir.Sync()
	})
	return errors.Join(err, failure)
}

func (s *Store) recoverImages() error {
	prefixes, err := db.Column[string](s.db, "SELECT DISTINCT substr(sha256,1,1) FROM pending_image_tasks")
	if err != nil || len(prefixes) == 0 {
		return err
	}
	root, err := imagesRoot(s.dir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, prefix := range prefixes {
		err = errors.Join(err, s.reconcile(root, prefix))
	}
	return err
}

// Wake requests a cleanup pass after image references may have changed.
func (s *Store) Wake() {
	s.cleanup.Notify()
}

// Worker processes outstanding tasks on startup, then waits for notifications
// or a retry after a transient filesystem or database failure.
func (s *Store) Worker(ctx context.Context) {
	for ctx.Err() == nil {
		delay := time.Duration(-1)
		if err := s.recoverImages(); err != nil {
			log.Printf("Image recovery will retry: %v", err)
			delay = 5 * time.Second
		}
		if !s.cleanup.Wait(ctx, delay) {
			return
		}
	}
}
