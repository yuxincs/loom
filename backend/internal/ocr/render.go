//go:build !loomfixtures

package ocr

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"os/exec"
	"strings"

	"github.com/yuxincs/loom/backend/internal/media"
)

// Decode only a single image. Inspect chunk boundaries rather than matching
// "acTL" inside compressed PNG data, where it may occur by chance.
func animatedPNG(data []byte) bool {
	for data = data[8:]; len(data) >= 12; {
		switch string(data[4:8]) {
		case "acTL":
			return true
		case "IDAT", "IEND":
			return false
		}
		size := int64(binary.BigEndian.Uint32(data)) + 12
		if size > int64(len(data)) {
			break
		}
		data = data[size:]
	}
	return false
}

func decodeScan(data []byte) (pixels *image.RGBA, err error) {
	// A malformed scan must not escape the decoder boundary and crash
	// an indexing worker. All decoder state is local to this invocation.
	defer func() {
		if recover() != nil {
			pixels, err = nil, ErrRejected
		}
	}()
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Width > 100000 || cfg.Height < 1 || cfg.Height > 100000 ||
		int64(cfg.Width)*int64(cfg.Height) > scanPixels || kind == "png" && animatedPNG(data) {
		return nil, ErrRejected
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || src.Bounds().Dx() != cfg.Width || src.Bounds().Dy() != cfg.Height {
		return nil, ErrRejected
	}
	return media.OnWhite(src), nil
}

// Check every PDF sheet before inference. pdfinfo reports CropBox sizes in
// points, while the OCR canvas uses two pixels per point (144 dpi).
func checkPDF(ctx context.Context, data []byte, pages int) error {
	info, err := media.PDFInfo(ctx, data, "-f", "1", "-l", "100", "-")
	if err != nil {
		return renderError(ctx, err)
	}
	if media.ParsePageCount(info) != pages {
		return ErrRejected
	}
	seen := 0
	for line := range bytes.Lines(info) {
		if !bytes.HasPrefix(line, []byte("Page ")) || !bytes.Contains(line, []byte(" size:")) {
			continue
		}
		var page int
		var w, h float64
		if _, err := fmt.Sscanf(string(line), "Page %d size: %f x %f pts", &page, &w, &h); err != nil || page != seen+1 {
			return ErrRejected
		}
		w, h = 2*w, 2*h
		if !(w >= 1 && w <= 65535 && h >= 1 && h <= 65535 && math.Ceil(w)*math.Ceil(h) <= scanPixels) {
			return ErrRejected
		}
		seen++
	}
	if seen != pages {
		return ErrRejected
	}
	return nil
}

func renderError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return ErrRejected
	}
	return err
}

// Poppler emits concatenated binary PPM images. Pipe the entire PDF once,
// decoding one sheet at a time without temporary files or a PNG round trip.
func readScan(ctx context.Context, data []byte, pdf bool, pages int, process func(int, *image.RGBA) error) error {
	if pages < 1 || pages > 100 {
		return ErrRejected
	}
	if !pdf {
		if pages != 1 {
			return ErrRejected
		}
		im, err := decodeScan(data)
		if err != nil {
			return err
		}
		return process(1, im)
	}
	if err := checkPDF(ctx, data, pages); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pdftoppm", "-r", "144", "-cropbox", "-")
	cmd.Stdin = bytes.NewReader(data)
	var diagnostic renderDiagnostic
	cmd.Stderr = &diagnostic
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return renderError(ctx, err)
	}
	reader := bufio.NewReaderSize(stdout, 128<<10)
	for i := 1; i <= pages; i++ {
		var im *image.RGBA
		im, err = readPPM(reader)
		if err == nil {
			err = process(i, im)
		}
		if err != nil {
			break
		}
	}
	if err == nil {
		if _, end := reader.ReadByte(); end != io.EOF {
			err = ErrRejected
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
		_ = cmd.Wait()
		return err
	}
	if err = cmd.Wait(); err != nil {
		return renderError(ctx, err)
	}
	// A scan can consist entirely of a single embedded image. Reject
	// incomplete pages even when Poppler returns success after a decode error.
	if diagnostic.failed {
		return ErrRejected
	}
	return nil
}

// Discard Poppler's document-specific messages and retain just enough of
// the previous write to catch a diagnostic split across pipe boundaries.
type renderDiagnostic struct {
	tail   string
	failed bool
}

func (d *renderDiagnostic) Write(data []byte) (int, error) {
	msg := d.tail + string(data)
	if strings.Contains(msg, "Syntax Error") || strings.Contains(msg, "I/O Error") || strings.Contains(msg, "Internal Error") {
		d.failed = true
	}
	d.tail = msg[max(0, len(msg)-16):]
	return len(data), nil
}

func readPPM(r *bufio.Reader) (*image.RGBA, error) {
	var w, h int
	if _, err := fmt.Fscanf(r, "P6\n%d %d\n255\n", &w, &h); err != nil ||
		w < 1 || w > 65535 || h < 1 || h > 65535 || int64(w)*int64(h) > scanPixels {
		return nil, ErrRejected
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	rgb := make([]byte, 3*w)
	for y := range h {
		if _, err := io.ReadFull(r, rgb); err != nil {
			return nil, ErrRejected
		}
		row := dst.Pix[y*dst.Stride:]
		for x := range w {
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = rgb[3*x], rgb[3*x+1], rgb[3*x+2], 255
		}
	}
	return dst, nil
}
