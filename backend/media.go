package main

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

func scanMIME(data []byte) string {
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

func parsePageCount(info []byte) int {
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

func pdfInfo(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pdfinfo", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	return cmd.Output()
}

func pdfPageCount(ctx context.Context, path string) (int, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	info, err := pdfInfo(ctx, nil, path)
	if err != nil {
		return 0, err
	}
	n := parsePageCount(info)
	if n == 0 {
		return 0, errors.New("missing PDF page count")
	}
	return n, nil
}

// Always composite onto paper white before processing transparent scans.
// Normalize the origin for transforms and crops measured from the top left.
func onWhite(src image.Image) *image.RGBA {
	b := src.Bounds()
	if rgba, ok := src.(*image.RGBA); ok && b.Min == (image.Point{}) && rgba.Opaque() {
		return rgba
	}
	dst := image.NewRGBA(b.Sub(b.Min))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}
