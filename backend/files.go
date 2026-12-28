package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

func fileSuffix(mime string) string {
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

func corrected(raw *string) bool {
	return raw != nil && *raw != "[]"
}

func outputMIME(mime string, corrections *string) string {
	if corrected(corrections) && (mime == "image/heif" || mime == "image/heic") {
		return "image/png"
	}
	return mime
}

func syncDir(dir string) error {
	f, err := openManagedAt(unix.AT_FDCWD, dir, true)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func removeManagedFile(path string) error {
	err := unix.Unlink(path)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

func removeScratchDir(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		log.Print("Could not remove temporary document files")
	}
}

func modifiedLink(dir, source string) string {
	relative, err := filepath.Rel(dir, source)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return source
	}
	return filepath.Join("..", relative)
}

func modifiedReady(dir, output, source string, changed bool) bool {
	if changed {
		stat, err := os.Lstat(output)
		return err == nil && stat.Mode().IsRegular() && stat.Size() != 0
	}
	link, err := os.Readlink(output)
	return err == nil && link == modifiedLink(dir, source)
}

func (a *app) initFiles() error {
	if err := a.adoptOriginals(); err != nil {
		return err
	}
	if err := a.migrateEdits(); err != nil {
		return err
	}
	// Repair only missing or damaged outputs on startup.
	return transaction(a.db, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id,path,page_corrections,e.document_id IS NOT NULL,m.name
			FROM documents LEFT JOIN edited_documents e ON e.document_id=id
			LEFT JOIN modified_files m ON m.document_id=id
			WHERE NOT EXISTS(SELECT 1 FROM pending_files WHERE document_id=id)`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var repair []int64
		for rows.Next() {
			var id int64
			var source string
			var corrections, name *string
			var edited bool
			if err := rows.Scan(&id, &source, &corrections, &edited, &name); err != nil {
				return err
			}
			if name != nil {
				output, err := modifiedPath(a.dir, *name)
				if err != nil {
					return err
				}
				if modifiedReady(a.dir, output, source, edited || corrected(corrections)) {
					continue
				}
			}
			repair = append(repair, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range repair {
			if _, err := tx.Exec("INSERT INTO pending_files(document_id) VALUES(?)", id); err != nil {
				return err
			}
		}
		return nil
	})
}

type fileTask struct {
	path                       string
	mime, corrections          *string
	edited                     bool
	retiredOriginal            *string
	title                      string
	previous, previousRevision *string
}

func readFileTask(q dbtx, id int64) (*fileTask, error) {
	t := new(fileTask)
	err := q.QueryRow(`SELECT coalesce(d.path,p.retired_path),d.mime,d.page_corrections,
		e.document_id IS NOT NULL,p.retired_original,
		CASE WHEN d.title<>'' THEN d.title WHEN d.status='processing' THEN 'Processing document'
		ELSE 'Untitled' END,m.name,m.revision
		FROM pending_files p LEFT JOIN documents d ON d.id=p.document_id
		LEFT JOIN edited_documents e ON e.document_id=d.id
		LEFT JOIN modified_files m ON m.document_id=d.id WHERE p.document_id=?`, id).
		Scan(&t.path, &t.mime, &t.corrections, &t.edited, &t.retiredOriginal, &t.title, &t.previous, &t.previousRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return t, err
}

func (t *fileTask) prepare(dir, temp, rev string) (err error) {
	if !corrected(t.corrections) {
		if t.edited {
			return os.Link(t.path, temp)
		}
		return os.Symlink(modifiedLink(dir, t.path), temp)
	}
	// A title change alone never requires re-encoding a corrected file.
	if t.previous != nil && t.previousRevision != nil && *t.previousRevision == rev {
		old, err := modifiedPath(dir, *t.previous)
		if err != nil {
			return err
		}
		if modifiedReady(dir, old, t.path, true) {
			return os.Link(old, temp)
		}
	}
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := renderModified(t.path, file, *t.mime, *t.corrections); err != nil {
		return err
	}
	stat, err := file.Stat()
	if err != nil {
		return err
	}
	if stat.Size() == 0 {
		return errors.New("empty modified file")
	}
	return file.Sync()
}

// The library lock excludes other writer processes. Serialize publication
// inside this process, without holding a SQLite transaction while rendering.
var filePublication sync.Mutex

func (a *app) applyFile(id int64) error {
	filePublication.Lock()
	defer filePublication.Unlock()
	folder := filepath.Join(a.dir, "modified")
	temp := filepath.Join(folder, fmt.Sprintf(".%d.tmp", id))
	for {
		plan, err := readFileTask(a.db, id)
		if err != nil || plan == nil {
			return err
		}
		if err := removeManagedFile(temp); err != nil {
			return err
		}
		rev := revision(plan.path, plan.corrections)
		var output *fileTarget
		if plan.mime != nil {
			if err := plan.prepare(a.dir, temp, rev); err != nil {
				return errors.Join(err, removeManagedFile(temp))
			}
			base := fileName(plan.title, *plan.mime, outputMIME(*plan.mime, plan.corrections))
			output, err = a.reserveFileName(id, base)
			if err != nil {
				return errors.Join(err, removeManagedFile(temp))
			}
		}
		err = transaction(a.db, func(tx *sql.Tx) error {
			current, err := readFileTask(tx, id)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, plan) {
				// The current job inherits this reservation after a racing
				// update, rename or deletion. Retry with its new snapshot.
				return removeManagedFile(temp)
			}
			ok, err := a.publishFile(tx, id, temp, output, rev)
			if err != nil || !ok {
				return err
			}
			if err := syncDir(folder); err != nil {
				return err
			}
			if output == nil {
				if err := unlinkUpload(tx, a.dir, plan.path); err != nil {
					return err
				}
				if plan.retiredOriginal != nil {
					if err := unlinkUpload(tx, a.dir, *plan.retiredOriginal); err != nil {
						return err
					}
				}
			}
			_, err = tx.Exec("DELETE FROM pending_files WHERE document_id=?", id)
			return err
		})
		if err != nil {
			return err
		}
	}
}

func (a *app) modifiedName(id int64) (string, error) {
	var name string
	err := a.db.QueryRow("SELECT name FROM modified_files WHERE document_id=?", id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func (a *app) openModified(id int64, source, mime string, corrections *string) (*os.File, string, error) {
	edited, err := exists(a.db, "SELECT 1 FROM edited_documents WHERE document_id=?", id)
	if err != nil {
		return nil, "", err
	}
	changed := edited || corrected(corrections)
	name, err := a.modifiedName(id)
	if err != nil {
		return nil, "", err
	}
	var output string
	if name != "" {
		output, err = modifiedPath(a.dir, name)
		if err != nil {
			return nil, "", err
		}
	}
	if name == "" || !modifiedReady(a.dir, output, source, changed) {
		_, err = a.db.Exec(`INSERT INTO pending_files(document_id)
			SELECT id FROM documents WHERE id=? AND path=? AND page_corrections IS ?
			ON CONFLICT(document_id) DO NOTHING`, id, source, corrections)
		if err != nil {
			return nil, "", err
		}
	}
	pending, err := exists(a.db, "SELECT 1 FROM pending_files WHERE document_id=?", id)
	if err != nil {
		return nil, "", err
	}
	if pending {
		if err := a.applyFile(id); err != nil {
			notify(a.fileWake)
			return nil, "", err
		}
		name, err = a.modifiedName(id)
		if err != nil {
			return nil, "", err
		}
	}
	if name == "" {
		return nil, "", stale()
	}
	selected := source
	if changed {
		selected, err = modifiedPath(a.dir, name)
		if err != nil {
			return nil, "", err
		}
	}
	// Pin the inode before verifying ownership. An overlapping rename must
	// never serve a different document in the middle of a range request.
	f, openErr := openManagedAt(unix.AT_FDCWD, selected, false)
	current, err := exists(a.db, `SELECT 1 FROM documents d JOIN modified_files m ON m.document_id=d.id
		WHERE d.id=?1 AND d.path=?2 AND d.page_corrections IS ?3 AND m.name=?4
		AND NOT EXISTS(SELECT 1 FROM pending_files WHERE document_id=?1)`, id, source, corrections, name)
	if err != nil || !current {
		if f != nil {
			_ = f.Close()
		}
		if err == nil {
			err = stale()
		}
		return nil, "", err
	}
	return f, outputMIME(mime, corrections), openErr
}

func (a *app) processFiles(ids []int64) bool {
	ok := true
	for _, id := range ids {
		if err := a.applyFile(id); err != nil {
			log.Printf("Document %d file update deferred: %v", id, err)
			ok = false
		}
	}
	return ok
}

// A committed edit is successful even if its filesystem work needs retrying.
func (a *app) finishFiles(ids ...int64) {
	a.processFiles(ids)
	notify(a.fileWake)
}

func (a *app) fileWorker(ctx context.Context) {
	for ctx.Err() == nil {
		ids, err := column[int64](a.db, "SELECT document_id FROM pending_files ORDER BY retired_path IS NULL,document_id")
		delay := time.Duration(-1)
		if err != nil {
			log.Printf("Pending files will retry: %v", err)
			delay = time.Minute
		} else if !a.processFiles(ids) {
			delay = time.Minute
		} else if len(ids) > 0 {
			continue
		}
		if !waitFor(ctx, a.fileWake, delay) {
			return
		}
	}
}
