package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

func (a *app) initUploads() error {
	err := transaction(a.db, func(tx *sql.Tx) error {
		exists, err := hasTable(tx, "upload_receipts")
		if err != nil {
			return err
		}
		current, err := hasColumn(tx, "upload_receipts", "duplicate")
		if err != nil {
			return err
		}
		migrate := exists && !current
		if migrate {
			if err = execAll(tx, "ALTER TABLE upload_receipts RENAME TO old_upload_receipts"); err != nil {
				return err
			}
		}
		if err = execAll(tx, schema("upload_receipts.sql")); err != nil {
			return err
		}
		if migrate {
			err = execAll(tx, `INSERT INTO upload_receipts(device_id,key_hash,payload_hash,document_id)
                SELECT device_id,key_hash,payload_hash,document_id FROM old_upload_receipts;
                DROP TABLE old_upload_receipts;`)
			if err != nil {
				return err
			}
		}
		return execAll(tx, "CREATE INDEX IF NOT EXISTS receipts_document ON upload_receipts(document_id)")
	})
	if err != nil {
		return err
	}
	names, err := column[string](a.db, "SELECT name FROM pending_uploads")
	if err != nil {
		return err
	}
	for _, name := range names {
		if err = a.discardUpload(name); err != nil {
			return err
		}
	}
	return nil
}

func managedName(dir, path string) string {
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
	case filepath.Join(dir, "originals", name):
		return name
	case filepath.Join(dir, "revisions", name):
		return "revisions/" + name
	}
	return ""
}

func unlinkUpload(q dbtx, dir, path string) error {
	if managedName(dir, path) == "" {
		return nil
	}
	owned, err := exists(q, `SELECT 1 FROM documents WHERE path=?1 UNION ALL
        SELECT 1 FROM edited_documents WHERE original_path=?1`, path)
	if err != nil || owned {
		return err
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func (a *app) discardUpload(name string) error {
	return transaction(a.db, func(tx *sql.Tx) error {
		pending, err := changed(tx.Exec("DELETE FROM pending_uploads WHERE name=?", name))
		if err != nil || !pending {
			return err
		}
		path := filepath.Join(a.dir, "originals", name)
		if strings.HasPrefix(name, "revisions/") {
			path = filepath.Join(a.dir, name)
		}
		if name == "" || managedName(a.dir, path) != name {
			return nil
		}
		return unlinkUpload(tx, a.dir, path)
	})
}

// Commit the reservation before creating the file. The publishing transaction
// takes ownership by removing the reservation together with inserting its row.
func (a *app) reserveUpload(suffix string, revision bool) (name, path string, file *os.File, err error) {
	folder := "originals"
	if revision {
		folder = "revisions"
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return
	}
	path = filepath.Join(a.dir, folder, id.String()+"."+suffix)
	name = managedName(a.dir, path)
	if name == "" {
		err = errors.New("Invalid file reservation")
		return
	}
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		err = errors.New("Original name already in use")
		return
	}
	if _, err = a.db.Exec("INSERT INTO pending_uploads(name) VALUES(?)", name); err != nil {
		return
	}
	file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_, cleanup := a.db.Exec("DELETE FROM pending_uploads WHERE name=?", name)
		err = errors.Join(err, cleanup)
	}
	return
}

func syncUpload(path string, f *os.File) error {
	err := f.Chmod(0400)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

type receipt struct {
	device       int64
	key, payload [sha256.Size]byte
}
type outcome struct {
	id                           int64
	created, duplicate, replayed bool
	conflict, gone               bool
}

func uploadKey(h http.Header) (*[sha256.Size]byte, error) {
	fields := h.Values("Idempotency-Key")
	if len(fields) == 0 {
		return nil, nil
	}
	if len(fields) != 1 || len(fields[0]) < 1 || len(fields[0]) > 128 {
		return nil, bad("Invalid Idempotency-Key")
	}
	for _, b := range fields[0] {
		letter := b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
		digit := b >= '0' && b <= '9'
		if !letter && !digit && !strings.ContainsRune("._~-", b) {
			return nil, bad("Invalid Idempotency-Key")
		}
	}
	key := sha256.Sum256([]byte(fields[0]))
	return &key, nil
}

func mergeReceipt(device int64, headers http.Header, encoded []byte) (*receipt, error) {
	key, err := uploadKey(headers)
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, bad("Missing Idempotency-Key")
	}
	payload := sha256.Sum256(append([]byte("loom:merge:1\x00"), encoded...))
	return &receipt{device, *key, payload}, nil
}

func (r *receipt) record(tx *sql.Tx, id int64, duplicate bool) error {
	if r == nil {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO upload_receipts(device_id,key_hash,payload_hash,document_id,duplicate)
        VALUES(?,?,?,?,?)`, r.device, r.key[:], r.payload[:], id, duplicate)
	return err
}

func (r *receipt) lookup(q dbtx) (*outcome, error) {
	if r == nil {
		return nil, nil
	}
	var same, duplicate bool
	var id sql.NullInt64
	err := q.QueryRow(`SELECT payload_hash=?1,document_id,duplicate FROM upload_receipts
        WHERE device_id=?2 AND key_hash=?3`, r.payload[:], r.device, r.key[:]).Scan(&same, &id, &duplicate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &outcome{id: id.Int64, conflict: !same, gone: !id.Valid, duplicate: duplicate, replayed: true}, nil
}

func (o *outcome) respond(a *app, w http.ResponseWriter) error {
	gone := fail(410, "Uploaded document has been deleted")
	switch {
	case o.conflict:
		return fail(409, "Idempotency-Key already used for another upload")
	case o.gone:
		return gone
	case o.created:
		return a.one(w, o.id, false, 201)
	}
	if o.replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	if err := a.one(w, o.id, o.duplicate, 200); err != nil {
		w.Header().Del("Idempotency-Replayed")
		var f *failure
		if errors.As(err, &f) && f.status == 404 {
			return gone
		}
		return err
	}
	return nil
}

func existingUpload(tx *sql.Tx, r *receipt, hash []byte) (*outcome, error) {
	prior, err := r.lookup(tx)
	if err != nil || prior != nil {
		return prior, err
	}
	id, err := findDuplicate(tx, hash)
	if err != nil || id == 0 {
		return nil, err
	}
	if err = r.record(tx, id, true); err != nil {
		return nil, err
	}
	return &outcome{id: id, duplicate: true}, nil
}

func (a *app) upload(w http.ResponseWriter, r *http.Request) error {
	key, err := uploadKey(r.Header)
	if err != nil {
		return err
	}
	form, err := r.MultipartReader()
	if err != nil {
		return bad("Invalid multipart upload")
	}
	var title string
	var data []byte
	for {
		part, err := form.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return bad("Invalid multipart upload")
		}
		switch part.FormName() {
		case "title":
			b, err := io.ReadAll(part)
			if err != nil || !utf8.Valid(b) {
				return bad("Invalid title")
			}
			title = strings.TrimSpace(string(b))
		case "file":
			if data != nil {
				return bad("Unexpected field")
			}
			data, err = io.ReadAll(io.LimitReader(part, (32<<20)+1))
			if err != nil {
				return bad("Cannot read file")
			}
			if len(data) > 32<<20 {
				return fail(413, "Maximum upload is 32 MiB")
			}
		default:
			return bad("Unexpected field")
		}
	}
	if utf8.RuneCountInString(title) > 240 {
		return bad("Title too long")
	}
	if data == nil {
		return bad("Missing file")
	}
	hash := sha256.Sum256(data)
	var rec *receipt
	if key != nil {
		payload := sha256.New()
		payload.Write(binary.BigEndian.AppendUint64(nil, uint64(len(title))))
		payload.Write([]byte(title))
		payload.Write(data)
		rec = &receipt{device: deviceID(r), key: *key}
		copy(rec.payload[:], payload.Sum(nil))
	}
	var prior *outcome
	err = transaction(a.db, func(tx *sql.Tx) error {
		var e error
		prior, e = existingUpload(tx, rec, hash[:])
		return e
	})
	if err != nil {
		return err
	}
	if prior != nil {
		return prior.respond(a, w)
	}
	mime := scanMIME(data)
	if mime == "" {
		return fail(415, "Expected PDF, JPEG or PNG")
	}
	result, err := a.storeUpload(title, data, mime, rec, hash[:])
	if err != nil {
		return err
	}
	return result.respond(a, w)
}

func uploadPages(ctx context.Context, path, mime string, data []byte) (int, error) {
	if mime == "application/pdf" {
		n, err := pdfPageCount(ctx, path)
		if err != nil || n < 1 || n > 100 {
			return 0, bad("Expected a readable PDF with 1–100 pages")
		}
		return n, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, bad("Invalid image")
	}
	if uint64(cfg.Width)*uint64(cfg.Height) > 40000000 {
		return 0, bad("Maximum image size is 40 megapixels")
	}
	return 1, nil
}

func (a *app) storeUpload(title string, data []byte, mime string, rec *receipt, hash []byte) (result *outcome, err error) {
	name, path, f, err := a.reserveUpload(fileSuffix(mime), false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil || result == nil || !result.created {
			err = errors.Join(err, a.discardUpload(name))
		}
	}()
	if _, err = f.Write(data); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if err = syncUpload(path, f); err != nil {
		return nil, err
	}
	pages, err := uploadPages(a.models.root, path, mime, data)
	if err != nil {
		return nil, err
	}
	err = transaction(a.db, func(tx *sql.Tx) error {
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
		if err = setFileHash(tx, id, hash); err != nil {
			return err
		}
		if err = rec.record(tx, id, false); err != nil {
			return err
		}
		ok, err := changed(tx.Exec("DELETE FROM pending_uploads WHERE name=?", name))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("Missing file reservation")
		}
		result = &outcome{id: id, created: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result.created {
		notify(a.wake)
		a.finishFiles(result.id)
	}
	return result, nil
}
