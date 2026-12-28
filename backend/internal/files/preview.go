package files

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os/exec"
	"strconv"

	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/pages"
	"github.com/yuxincs/loom/backend/internal/problem"
	"golang.org/x/image/draw"
)

// Preview describes one page of a checked source revision. Preparation
// resolves the corrections before the caller acquires a rendering slot.
type Preview struct {
	path, mime         string
	page, width, angle int
	deskew             float64
}

// Preview returns a thumbnail plan for a page of the current source.
// Original mode skips rotation and deskew.
func (store *Store) Preview(ctx context.Context, id int64, revision *string, page, width int, original bool) (*Preview, error) {
	src, err := store.source(ctx, id, revision)
	if err != nil {
		return nil, err
	}
	p := &Preview{path: src.path, mime: src.mime, page: page, width: width}
	if !original {
		corrections, err := pages.RestoreCorrections(src.corrections, math.MaxUint32)
		if err != nil {
			return nil, err
		}
		p.angle, p.deskew = corrections.At(page)
	}
	return p, nil
}

func thumbnailJPEG(src image.Image, angle int, deskew float64) ([]byte, error) {
	var data bytes.Buffer
	err := jpeg.Encode(&data, media.Rotate(src, angle, deskew), &jpeg.Options{Quality: 86})
	return data.Bytes(), err
}

// Render generates the preview as a JPEG.
func (p *Preview) Render(ctx context.Context) ([]byte, error) {
	if p.mime == "application/pdf" {
		n := strconv.Itoa(p.page)
		format := "-jpeg"
		if p.angle != 0 || p.deskew != 0 {
			format = "-png"
		}
		data, err := exec.CommandContext(ctx, "pdftocairo", format, "-singlefile", "-f", n, "-l", n,
			"-scale-to", strconv.Itoa(min(p.width*3/2, 2400)), p.path, "-").Output()
		if err != nil || len(data) == 0 {
			return nil, problem.ErrMissing
		}
		if format == "-jpeg" {
			return data, nil
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return thumbnailJPEG(img, p.angle, p.deskew)
	}
	if p.page != 1 || (p.mime != "image/png" && p.mime != "image/jpeg") {
		return nil, problem.ErrMissing
	}
	img, err := decodeManagedImage(p.path, 0)
	if err != nil {
		return nil, err
	}
	w, h := p.width, 2400
	if p.angle == 90 || p.angle == 270 {
		w, h = h, w
	}
	b := img.Bounds()
	scale := min(float64(w)/float64(b.Dx()), float64(h)/float64(b.Dy()))
	target := func(n int) int { return max(1, int(math.Round(float64(n)*scale))) }
	out := image.NewRGBA(image.Rect(0, 0, target(b.Dx()), target(b.Dy())))
	draw.ApproxBiLinear.Scale(out, out.Bounds(), img, b, draw.Src, nil)
	return thumbnailJPEG(out, p.angle, p.deskew)
}
