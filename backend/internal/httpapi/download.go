package httpapi

import (
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// An explicitly empty revision must still trigger a precondition check.
func requestedRevision(q url.Values) *string {
	if !q.Has("revision") {
		return nil
	}
	revision := q.Get("revision")
	return &revision
}

// Support a single, unconditional byte range. Invalid or multipart ranges
// receive the entire representation. Empty selections are unsatisfiable.
func downloadRange(r *http.Request, size int64) (start, end int64, partial bool) {
	values := r.Header.Values("Range")
	if r.Method != http.MethodGet || r.Header.Values("If-Range") != nil || len(values) != 1 {
		return 0, size, false
	}
	unit, spec, ok := strings.Cut(values[0], "=")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, size, false
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok || first == "" && last == "" {
		return 0, size, false
	}
	// HTTP has no digit limit. Clamp positions or lengths past EOF.
	number := func(s string) (int64, bool) {
		for _, c := range s {
			if c < '0' || c > '9' {
				return 0, false
			}
		}
		n, _ := strconv.ParseUint(s, 10, 63)
		return min(int64(n), size), true
	}
	start, ok = number(first)
	if !ok {
		return 0, size, false
	}
	end, ok = number(last)
	if !ok {
		return 0, size, false
	}
	if first == "" {
		return size - end, size, true
	}
	if last == "" || end == size {
		return start, size, true
	}
	return start, end + 1, true
}

func attachmentHeader(name string) string {
	const hex = "0123456789ABCDEF"
	var out strings.Builder
	out.WriteString("attachment; filename*=UTF-8''")
	for _, b := range []byte(name) {
		out.WriteByte('%')
		out.WriteByte(hex[b>>4])
		out.WriteByte(hex[b&15])
	}
	return out.String()
}

func (s *server) download(w http.ResponseWriter, r *http.Request) error {
	query, err := documentQuery(r, "revision", "variant")
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	variant := "source"
	if query.Has("variant") {
		variant = query.Get("variant")
	}
	file, err := s.lib.Files.Open(r.Context(), id, requestedRevision(query), variant)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	header := w.Header()
	header.Set("Accept-Ranges", "bytes")
	start, end, partial := downloadRange(r, size)
	status := http.StatusOK
	if partial {
		if end <= start {
			header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			header.Set("Content-Length", "0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}
		status = http.StatusPartialContent
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, size))
	}
	header.Set("Content-Type", file.MIME)
	header.Set("Content-Length", strconv.FormatInt(end-start, 10))
	header.Set("Content-Disposition", attachmentHeader(file.Filename))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		// The response has started. Never append an error document to a file.
		if _, err := io.Copy(w, io.NewSectionReader(file, start, end-start)); err != nil && r.Context().Err() == nil {
			log.Printf("Document %d download interrupted: %v", id, err)
		}
	}
	return nil
}

func (s *server) thumbnail(w http.ResponseWriter, r *http.Request) error {
	q, err := documentQuery(r, "revision", "original", "width", "page")
	if err != nil {
		return err
	}
	width, page := 320, 1
	if q.Has("width") {
		width, _ = strconv.Atoi(q.Get("width"))
	}
	if q.Has("page") {
		page, _ = strconv.Atoi(q.Get("page"))
	}
	if width < 32 || width > 1600 || page < 1 || page > math.MaxUint32 {
		return bad("Invalid preview dimensions")
	}
	original := q.Get("original")
	if q.Has("original") && original != "true" && original != "false" {
		return bad("Invalid preview option")
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	preview, err := s.lib.Files.Preview(r.Context(), id, requestedRevision(q), page, width, original == "true")
	if err != nil {
		return err
	}
	select {
	case s.render <- struct{}{}:
	case <-r.Context().Done():
		return r.Context().Err()
	}
	data, err := preview.Render(r.Context())
	<-s.render
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(data)
	return nil
}
