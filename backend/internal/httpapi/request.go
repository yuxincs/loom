package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/yuxincs/loom/backend/internal/problem"
)

type failure struct {
	status int
	detail string
}

func (e *failure) Error() string        { return e.detail }
func fail(status int, msg string) error { return &failure{status, msg} }
func bad(msg string) error              { return fail(400, msg) }

func writeJSON(w http.ResponseWriter, status int, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
	return nil
}

func decodeJSON(r *http.Request, v any, strict bool) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	isJSON := media == "application/json" || strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json")
	if err != nil || !isJSON {
		return errors.New("Expected JSON")
	}
	d := json.NewDecoder(r.Body)
	if strict {
		d.DisallowUnknownFields()
	}
	if err = d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("Expected one JSON value")
	}
	return nil
}

func respondError(w http.ResponseWriter, err error) {
	var f *failure
	var p *problem.Error
	switch {
	case errors.As(err, &f):
		// Malformed request or another protocol-level error.
	case errors.As(err, &p):
		f = &failure{statusFor(p.Kind), p.Error()}
	case errors.Is(err, context.DeadlineExceeded):
		f = &failure{http.StatusServiceUnavailable, "Search timed out. Please retry."}
	default:
		log.Printf("Document operation failed: %v", err)
		f = &failure{http.StatusInternalServerError, "Document operation failed"}
	}
	_ = writeJSON(w, f.status, map[string]string{"detail": f.detail})
}

func statusFor(kind problem.Kind) int {
	switch kind {
	case problem.Invalid:
		return http.StatusBadRequest
	case problem.NotFound:
		return http.StatusNotFound
	case problem.Conflict:
		return http.StatusConflict
	case problem.Gone:
		return http.StatusGone
	case problem.Unsupported:
		return http.StatusUnsupportedMediaType
	case problem.Unprocessable:
		return http.StatusUnprocessableEntity
	case problem.Unavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, bad("Invalid ID")
	}
	return id, nil
}

func noContentByID(action func(int64) error) endpointHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := pathID(r)
		if err != nil {
			return err
		}
		if err := action(id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// POST creates a resource. PUT replaces the definition at the requested ID.
func saveDefinition[D, T any](w http.ResponseWriter, r *http.Request, save func(*int64, D) (T, error), def D) error {
	var id *int64
	status := http.StatusCreated
	if r.Method == http.MethodPut {
		value, err := pathID(r)
		if err != nil {
			return err
		}
		id = &value
		status = http.StatusOK
	}
	item, err := save(id, def)
	if err != nil {
		return err
	}
	return writeJSON(w, status, item)
}

// URL.Query drops malformed pairs. A malformed revision must never turn a
// conditional access into an unconditional one.
func documentQuery(r *http.Request, keys ...string) (url.Values, error) {
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, bad("Invalid document parameters")
	}
	for _, k := range keys {
		if len(params[k]) > 1 {
			return nil, bad("Invalid document parameters")
		}
	}
	return params, nil
}
