package refresh

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/media"
)

const maxPayloadBytes = 32 << 20

type source struct {
	markdown string
	image    []byte
	pages    int
	digest   []byte
}

func loadPayload(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() > maxPayloadBytes {
		return nil, nil
	}
	contents, err := io.ReadAll(io.LimitReader(f, maxPayloadBytes+1))
	if len(contents) > maxPayloadBytes {
		return nil, nil
	}
	return contents, err
}

func csvTable(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	reader := csv.NewReader(f)
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	rows, err := reader.ReadAll()
	if err != nil {
		return "", err
	}
	width := 0
	for _, row := range rows {
		width = max(width, len(row))
	}
	if width == 0 {
		return "", errors.New("empty CSV")
	}
	escape := strings.NewReplacer("\\", "\\\\", "|", "\\|", "&", "&amp;", "<", "&lt;", ">", "&gt;", "\r\n", "<br>", "\n", "<br>")
	var table strings.Builder
	for i, row := range rows {
		if i > 0 {
			table.WriteByte('\n')
		}
		table.WriteByte('|')
		for j := range width {
			table.WriteByte(' ')
			if j < len(row) {
				field := row[j]
				if !utf8.ValidString(field) {
					return "", errors.New("invalid CSV text")
				}
				if i == 0 && j == 0 {
					field = strings.TrimPrefix(field, "\ufeff")
				}
				table.WriteString(escape.Replace(field))
			}
			table.WriteString(" |")
		}
		if i == 0 {
			table.WriteString("\n|" + strings.Repeat(" --- |", width))
		}
	}
	return table.String(), nil
}

func (j job) load(ctx context.Context) (source, error) {
	f, err := os.Open(j.path)
	if err != nil {
		return source{}, err
	}
	header, err := io.ReadAll(io.LimitReader(f, 12))
	_ = f.Close()
	if err != nil {
		return source{}, err
	}
	kind := media.MIME(header)
	switch {
	case kind == "application/pdf":
		pages, err := media.PDFPageCount(ctx, j.path)
		if err != nil {
			return source{}, err
		}
		digest, err := duplicates.Fingerprint(j.path)
		return source{pages: pages, digest: digest}, err
	case kind != "":
		data, err := loadPayload(j.path)
		if err == nil && data == nil {
			err = errors.New("image exceeds OCR payload limit")
		}
		return source{image: data}, err
	case len(header) >= 8 && bytes.Equal(header[4:8], []byte("ftyp")):
		dir, err := os.MkdirTemp("", "loom-refresh-")
		if err != nil {
			return source{}, err
		}
		defer files.RemoveScratchDir(dir)
		png := filepath.Join(dir, "decoded.png")
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err = exec.CommandContext(ctx, "/usr/bin/sips", "-s", "format", "png", j.path, "--out", png).Run(); err != nil {
			return source{}, err
		}
		data, err := loadPayload(png)
		if err == nil && media.MIME(data) != "image/png" {
			err = errors.New("invalid decoded image")
		}
		return source{image: data}, err
	}
	mime, _, _ := strings.Cut(j.mime, ";")
	if strings.EqualFold(strings.TrimSpace(mime), "text/csv") {
		markdown, err := csvTable(j.path)
		return source{markdown: markdown}, err
	}
	return source{}, errors.New("unsupported document format")
}

// A nil section asks the caller to bisect the page range, then rasterize
// a single oversized or rejected page if necessary.
func (j job) section(ctx context.Context, pages, start, end int) ([]byte, error) {
	if start < 0 || start >= end || end > pages {
		return nil, errors.New("invalid PDF page range")
	}
	if end-start > 20 {
		return nil, nil
	}
	if start == 0 && end == pages {
		return loadPayload(j.path)
	}
	dir, err := os.MkdirTemp("", "loom-refresh-")
	if err != nil {
		return nil, err
	}
	defer files.RemoveScratchDir(dir)
	out := filepath.Join(dir, "section.pdf")
	if err = media.ConvertPDF(ctx, "merge", "-o", out, j.path, fmt.Sprintf("%d-%d", start+1, end)); err != nil {
		return nil, err
	}
	return loadPayload(out)
}

func (j job) raster(ctx context.Context, start, dpi int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	edge := strconv.Itoa((3000*dpi + 215) / 216)
	cmd := exec.CommandContext(ctx, "mutool", "draw", "-q", "-F", "png", "-c", "rgb", "-o", "-", "-b", "CropBox",
		"-r", strconv.Itoa(dpi), "-w", edge, "-h", edge, j.path, strconv.Itoa(start+1))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	if len(data) > maxPayloadBytes || media.MIME(data) != "image/png" {
		return nil, errors.New("invalid rasterized page")
	}
	return data, nil
}
