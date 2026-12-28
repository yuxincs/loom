package document

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"image"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/problem"
)

// Upload stores a new original or returns an existing document. Check again
// inside the publishing transaction in case another upload won the race.
func (s *Service) Upload(title string, data []byte, key *RequestKey) (*Outcome, error) {
	hash := sha256.Sum256(data)
	rec := uploadReceipt(key, title, data)
	var prior *writeResult
	err := db.Transaction(s.deps.DB, func(tx *sql.Tx) error {
		var err error
		prior, err = existingUpload(tx, rec, hash[:])
		return err
	})
	if err != nil {
		return nil, err
	}
	if prior != nil {
		return s.resolve(prior)
	}
	mime := media.MIME(data)
	if mime == "" {
		return nil, problem.New(problem.Unsupported, "Expected PDF, JPEG or PNG")
	}
	result, err := s.storeUpload(title, data, mime, rec, hash[:])
	if err != nil {
		return nil, err
	}
	return s.resolve(result)
}

func existingUpload(tx *sql.Tx, r *receipt, hash []byte) (*writeResult, error) {
	prior, err := r.lookup(tx)
	if err != nil || prior != nil {
		return prior, err
	}
	id, err := duplicates.Find(tx, hash)
	if err != nil || id == 0 {
		return nil, err
	}
	if err = r.record(tx, id, true); err != nil {
		return nil, err
	}
	return &writeResult{id: id, duplicate: true}, nil
}

func uploadPages(ctx context.Context, path, mime string, data []byte) (int, error) {
	if mime == "application/pdf" {
		n, err := media.PDFPageCount(ctx, path)
		if err != nil || n < 1 || n > 100 {
			return 0, problem.New(problem.Invalid, "Expected a readable PDF with 1–100 pages")
		}
		return n, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, problem.New(problem.Invalid, "Invalid image")
	}
	if uint64(cfg.Width)*uint64(cfg.Height) > 40000000 {
		return 0, problem.New(problem.Invalid, "Maximum image size is 40 megapixels")
	}
	return 1, nil
}

func (s *Service) storeUpload(title string, data []byte, mime string, rec *receipt, hash []byte) (result *writeResult, err error) {
	name, path, f, err := s.deps.Files.Reserve(files.Suffix(mime), false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil || result == nil || !result.created {
			err = errors.Join(err, s.deps.Files.Discard(name))
		}
	}()
	if _, err = f.Write(data); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if err = files.SyncUpload(path, f); err != nil {
		return nil, err
	}
	pages, err := uploadPages(s.deps.Root, path, mime, data)
	if err != nil {
		return nil, err
	}
	err = db.Transaction(s.deps.DB, func(tx *sql.Tx) error {
		prior, err := existingUpload(tx, rec, hash)
		if err != nil || prior != nil {
			result = prior
			return err
		}
		res, err := tx.Exec("INSERT INTO documents(title,pages,mime,path) VALUES(?,?,?,?)", title, pages, mime, path)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO ingest_jobs(document_id) VALUES(?)", id); err != nil {
			return err
		}
		if err = duplicates.SetFileHash(tx, id, hash); err != nil {
			return err
		}
		if err = rec.record(tx, id, false); err != nil {
			return err
		}
		if err = s.deps.Workflows.EnqueueUpload(tx, id, mime, pages); err != nil {
			return err
		}
		ok, err := db.Changed(tx.Exec("DELETE FROM pending_uploads WHERE name=?", name))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("Missing file reservation")
		}
		result = &writeResult{id: id, created: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result.created {
		s.deps.WakeIndex()
		s.deps.Workflows.Wake()
		s.deps.Files.Finish(result.id)
	}
	return result, nil
}
