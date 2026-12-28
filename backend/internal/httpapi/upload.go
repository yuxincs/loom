package httpapi

import (
	"crypto/sha256"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/document"
)

func uploadKey(r *http.Request) (*document.RequestKey, error) {
	fields := r.Header.Values("Idempotency-Key")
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
	return &document.RequestKey{DeviceID: deviceID(r), Hash: key}, nil
}

func writeOutcome(w http.ResponseWriter, o *document.Outcome) error {
	status := http.StatusOK
	if o.Created {
		status = http.StatusCreated
	}
	if o.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	if err := writeJSON(w, status, o.Document); err != nil {
		w.Header().Del("Idempotency-Replayed")
		return err
	}
	return nil
}

func (s *server) upload(w http.ResponseWriter, r *http.Request) error {
	key, err := uploadKey(r)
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
				return fail(http.StatusRequestEntityTooLarge, "Maximum upload is 32 MiB")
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
	result, err := s.lib.Documents.Upload(title, data, key)
	if err != nil {
		return err
	}
	return writeOutcome(w, result)
}
