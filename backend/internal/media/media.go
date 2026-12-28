// Package media identifies document formats and prepares images for OCR and display.
package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// MIME identifies a supported scan by its signature, returning "" for other data.
func MIME(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf"
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	default:
		return ""
	}
}

// ParsePageCount returns the number of pages from PDFInfo, or zero if unavailable.
func ParsePageCount(info []byte) int {
	count := 0
	for line := range bytes.Lines(info) {
		if s, ok := bytes.CutPrefix(line, []byte("Pages:")); ok {
			if n, err := strconv.Atoi(string(bytes.TrimSpace(s))); err == nil && n > 0 {
				count = n
			}
		}
	}
	return count
}

// PDFInfo runs pdfinfo in a fixed locale so its output can be parsed consistently.
func PDFInfo(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pdfinfo", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	return cmd.Output()
}

// PDFPageCount reads the page count of a PDF on disk.
func PDFPageCount(ctx context.Context, path string) (int, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	info, err := PDFInfo(ctx, nil, path)
	if err != nil {
		return 0, err
	}
	n := ParsePageCount(info)
	if n == 0 {
		return 0, errors.New("missing PDF page count")
	}
	return n, nil
}

// OnWhite composites transparent scans onto white and normalizes the origin
// for transforms and crops measured from the top left.
func OnWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	if rgba, ok := src.(*image.RGBA); ok && b.Min == (image.Point{}) && rgba.Opaque() {
		return rgba
	}
	dst := image.NewRGBA(b.Sub(b.Min))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}
