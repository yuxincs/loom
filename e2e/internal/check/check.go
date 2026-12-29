// Package check provides fail-fast assertions for the serial E2E scenarios.
// A failure unwinds the current run, including all deferred fixture cleanup.
// Catch only handles test failures. Programming errors still include a Go stack.
package check

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type failure struct{ error }

func fail(err error) {
	_, source, line, _ := runtime.Caller(2)
	panic(failure{fmt.Errorf("%s:%d: %w", filepath.Base(source), line, err)})
}

func That(valid bool, format string, args ...any) {
	if !valid {
		fail(fmt.Errorf(format, args...))
	}
}

func Must[T any](value T, err error) T {
	if err != nil {
		fail(err)
	}
	return value
}

func OK(err error) {
	if err != nil {
		fail(err)
	}
}

// Receive waits for a fixture event or a completion channel to close.
func Receive[T any](events <-chan T, timeout time.Duration, format string, args ...any) T {
	select {
	case event := <-events:
		return event
	case <-time.After(timeout):
		fail(fmt.Errorf(format, args...))
	}
	var zero T
	return zero
}

func Catch(fn func()) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if f, ok := p.(failure); ok {
				err = f.error
				return
			}
			panic(p)
		}
	}()
	fn()
	return nil
}

func Run(label string, fn func()) {
	if err := Catch(fn); err != nil {
		fail(fmt.Errorf("%s: %w", label, err))
	}
}

// JSON comparisons preserve array order and treat equivalent Go JSON types
// identically (including integers returned as float64 by encoding/json).
type Object = map[string]any

func JSON(v any) []byte { return Must(json.Marshal(v)) }

func Equal(got, want any) bool { return bytes.Equal(JSON(got), JSON(want)) }

func Expect(got, want any, label string) {
	if !Equal(got, want) {
		fail(fmt.Errorf("%s: got %s, want %s", label, JSON(got), JSON(want)))
	}
}

func Decode[T any](data []byte) T {
	var v T
	OK(json.Unmarshal(data, &v))
	return v
}

func Strict[T any](data []byte) T {
	var v T
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	OK(d.Decode(&v))
	That(d.Decode(new(any)) == io.EOF, "unexpected data after JSON")
	return v
}

// Called on the fixture servers' HTTP goroutines. Reject malformed requests
// with an HTTP error so failures reach the test through the public protocol.
func DecodeRequest(r *http.Request, out any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(media, "application/") || (media != "application/json" && !strings.HasSuffix(media, "+json")) {
		return false
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}

func Obj(v any) Object {
	obj, ok := v.(Object)
	if !ok {
		fail(fmt.Errorf("expected JSON object, got %T (%v)", v, v))
	}
	return obj
}

func Array(v any) []any {
	a, ok := v.([]any)
	if !ok {
		fail(fmt.Errorf("expected JSON array, got %T (%v)", v, v))
	}
	return a
}

func Rows(v any) []Object {
	a := Array(v)
	out := make([]Object, len(a))
	for i, v := range a {
		out[i] = Obj(v)
	}
	return out
}

func String(v any) string {
	s, ok := v.(string)
	if !ok {
		fail(fmt.Errorf("expected string, got %T (%v)", v, v))
	}
	return s
}

func Int(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		if n == float64(int64(n)) {
			return int64(n)
		}
	}
	fail(fmt.Errorf("expected integer, got %T (%v)", v, v))
	return 0
}
