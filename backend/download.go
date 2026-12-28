package main

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/image/draw"
	"golang.org/x/sys/unix"
)

type downloadSource struct {
	id                    int64
	path, mime, title     string
	corrections, original *string
}

func (a *app) downloadSource(r *http.Request, q url.Values) (*downloadSource, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	s := &downloadSource{id: id}
	err = a.reads.QueryRowContext(r.Context(), `SELECT path,mime,CASE WHEN title<>'' THEN title WHEN status='processing'
		THEN 'Processing document' ELSE 'Untitled' END,page_corrections,original_path FROM documents
		LEFT JOIN edited_documents ON document_id=id WHERE id=?`, id).
		Scan(&s.path, &s.mime, &s.title, &s.corrections, &s.original)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing()
	}
	if err != nil {
		return nil, err
	}
	if q.Has("revision") && q.Get("revision") != revision(s.path, s.corrections) {
		return nil, stale()
	}
	return s, nil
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

func (a *app) download(w http.ResponseWriter, r *http.Request) error {
	query, err := documentQuery(r, "revision", "variant")
	if err != nil {
		return err
	}
	s, err := a.downloadSource(r, query)
	if err != nil {
		return err
	}
	var file *os.File
	mime := s.mime
	variant := query.Get("variant")
	if variant == "modified" {
		file, mime, err = a.openModified(s.id, s.path, s.mime, s.corrections)
		if err != nil {
			return err
		}
	} else {
		path := s.path
		if variant == "original" {
			if s.original != nil {
				path = *s.original
			}
		} else if query.Has("variant") && variant != "source" {
			return bad("Invalid file variant")
		}
		file, err = openManagedAt(unix.AT_FDCWD, path, false)
		if err != nil {
			return missing()
		}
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
	header.Set("Content-Type", mime)
	header.Set("Content-Length", strconv.FormatInt(end-start, 10))
	header.Set("Content-Disposition", attachmentHeader(fileName(s.title, s.mime, mime)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		// The response has started. Never append an error document to a file.
		if _, err := io.Copy(w, io.NewSectionReader(file, start, end-start)); err != nil && r.Context().Err() == nil {
			log.Printf("Document %d download interrupted: %v", s.id, err)
		}
	}
	return nil
}

func thumbnailJPEG(src image.Image, angle int, deskew float64) ([]byte, error) {
	var data bytes.Buffer
	err := jpeg.Encode(&data, rotateScan(src, angle, deskew), &jpeg.Options{Quality: 86})
	return data.Bytes(), err
}

func (s *downloadSource) thumbnail(r *http.Request, page, width, angle int, deskew float64) ([]byte, error) {
	if s.mime == "application/pdf" {
		n := strconv.Itoa(page)
		format := "-jpeg"
		if angle != 0 || deskew != 0 {
			format = "-png"
		}
		data, err := exec.CommandContext(r.Context(), "pdftocairo", format, "-singlefile", "-f", n, "-l", n,
			"-scale-to", strconv.Itoa(min(width*3/2, 2400)), s.path, "-").Output()
		if err != nil || len(data) == 0 {
			return nil, missing()
		}
		if format == "-jpeg" {
			return data, nil
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return thumbnailJPEG(img, angle, deskew)
	}
	if page != 1 || (s.mime != "image/png" && s.mime != "image/jpeg") {
		return nil, missing()
	}
	img, err := decodeManagedImage(s.path, 0)
	if err != nil {
		return nil, err
	}
	w, h := width, 2400
	if angle == 90 || angle == 270 {
		w, h = h, w
	}
	b := img.Bounds()
	scale := min(float64(w)/float64(b.Dx()), float64(h)/float64(b.Dy()))
	target := func(n int) int { return max(1, int(math.Round(float64(n)*scale))) }
	out := image.NewRGBA(image.Rect(0, 0, target(b.Dx()), target(b.Dy())))
	draw.ApproxBiLinear.Scale(out, out.Bounds(), img, b, draw.Src, nil)
	return thumbnailJPEG(out, angle, deskew)
}

func (a *app) thumbnail(w http.ResponseWriter, r *http.Request) error {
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
	s, err := a.downloadSource(r, q)
	if err != nil {
		return err
	}
	var angle int
	var deskew float64
	if original != "true" {
		corrections, err := restoreCorrections(s.corrections, math.MaxUint32)
		if err != nil {
			return err
		}
		angle, deskew = corrections.at(page)
	}
	select {
	case a.render <- struct{}{}:
	case <-r.Context().Done():
		return r.Context().Err()
	}
	data, err := s.thumbnail(r, page, width, angle, deskew)
	<-a.render
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(data)
	return nil
}
