package files

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/yuxincs/loom/backend/internal/problem"
	"golang.org/x/sys/unix"
)

type source struct {
	path, mime, title     string
	corrections, original *string
}

func (store *Store) source(ctx context.Context, id int64, revision *string) (*source, error) {
	var src source
	err := store.reads.QueryRowContext(ctx, `SELECT path,mime,CASE WHEN title<>'' THEN title WHEN status='processing'
		THEN 'Processing document' ELSE 'Untitled' END,page_corrections,original_path FROM documents
		LEFT JOIN edited_documents ON document_id=id WHERE id=?`, id).
		Scan(&src.path, &src.mime, &src.title, &src.corrections, &src.original)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, problem.ErrMissing
	}
	if err != nil {
		return nil, err
	}
	if revision != nil && *revision != Revision(src.path, src.corrections) {
		return nil, problem.ErrStale
	}
	return &src, nil
}

// Download pins the selected inode and carries its matching media type and
// suggested filename. The caller must close the file after reading.
type Download struct {
	*os.File
	MIME     string
	Filename string
}

// Open resolves a document variant at the requested revision, if supplied.
func (store *Store) Open(ctx context.Context, id int64, revision *string, variant string) (*Download, error) {
	src, err := store.source(ctx, id, revision)
	if err != nil {
		return nil, err
	}
	var file *os.File
	mime := src.mime
	switch variant {
	case "modified":
		file, mime, err = store.openModified(id, src.path, src.mime, src.corrections)
		if err != nil {
			return nil, err
		}
	case "source", "original":
		path := src.path
		if variant == "original" && src.original != nil {
			path = *src.original
		}
		file, err = OpenAt(unix.AT_FDCWD, path, false)
		if err != nil {
			return nil, problem.ErrMissing
		}
	default:
		return nil, problem.New(problem.Invalid, "Invalid file variant")
	}
	return &Download{File: file, MIME: mime, Filename: fileName(src.title, src.mime, mime)}, nil
}
