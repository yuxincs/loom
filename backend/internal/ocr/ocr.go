// Package ocr extracts page-aligned Markdown and figures from scans and PDFs.
package ocr

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/yuxincs/loom/backend/internal/figure"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/pages"
)

// ErrRejected identifies unreadable or oversized scans. A caller may retry a
// PDF in smaller sections or rasterize the affected page.
var ErrRejected = errors.New("unreadable scan or exceeds page or pixel limits")

// Result contains a validated transcript and references to its extracted figures.
type Result struct {
	Markdown    string            `json:"markdown"`
	Ranges      pages.Ranges      `json:"page_ranges"`
	Corrections pages.Corrections `json:"page_corrections"`
	Title       *string           `json:"title"`
	MetadataMS  *float64          `json:"metadata_ms"`
	Crops       []figure.Crop     `json:"-"`
}

// StoreFigures receives distinct PNGs after the transcript has been validated.
// Consume next once per hash, in order, before returning. The caller owns
// reservations and must release them even if Recognize subsequently fails.
type StoreFigures func(ctx context.Context, hashes []string, next func(string) ([]byte, error)) error

// Recognize decodes one document and streams its figures to store. No source
// data or figure readers are retained by the engine after this call.
func (e *Engine) Recognize(ctx context.Context, c *inference.Client, data []byte, count int, store StoreFigures) (*Result, error) {
	mime := media.MIME(data)
	if mime == "" {
		return nil, ErrRejected
	}
	out := &Result{}
	if c.LegacyOCR() {
		if err := receiveLegacyOCR(ctx, c, mime, data, count, out, store); err != nil {
			return nil, err
		}
		// During a staggered migration a separate metadata provider may
		// already own title generation.
		if !c.LegacyMetadata() {
			out.Title, out.MetadataMS = nil, nil
		}
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	source := extraction{Result: out, pdf: mime == "application/pdf"}
	defer source.close()
	if err := e.extract(ctx, c, data, count, &source); err != nil {
		return nil, err
	}
	if err := source.checkpoint(ctx, count, store); err != nil {
		return nil, err
	}
	return out, nil
}

// Distinct PNGs are spooled once in first-occurrence order until every
// region succeeds. An unlinked scratch file cannot be orphaned by a crash.
type extraction struct {
	*Result
	pdf    bool
	spool  *os.File
	hashes []string
	sizes  map[string]int
}

func (e *extraction) close() {
	if e.spool != nil {
		_ = e.spool.Close()
	}
}

func (e *extraction) figure(page, order int, bbox [4]int, size [2]int, png []byte) (string, error) {
	id := "input"
	if e.pdf {
		id = fmt.Sprintf("input_page_%03d", page)
	}
	src := fmt.Sprintf("imgs/%s/%03d_img_in_image_box_%d_%d_%d_%d.png", id, order, bbox[0], bbox[1], bbox[2], bbox[3])
	hash := fmt.Sprintf("%x", sha256.Sum256(png))
	clockwise, deskew := e.Corrections.At(page)
	crop, err := figure.Recognized(src, hash, page, bbox, size, -float64(clockwise)-deskew)
	if err != nil {
		return "", err
	}
	e.Crops = append(e.Crops, crop)
	if _, ok := e.sizes[hash]; ok {
		return src, nil
	}
	if e.spool == nil {
		e.spool, err = os.CreateTemp("", "loom-ocr-*")
		if err != nil {
			return "", err
		}
		if err = os.Remove(e.spool.Name()); err != nil {
			return "", err
		}
		e.sizes = make(map[string]int)
	}
	if _, err := e.spool.Write(png); err != nil {
		return "", err
	}
	e.hashes = append(e.hashes, hash)
	e.sizes[hash] = len(png)
	return src, nil
}

func (e *extraction) checkpoint(ctx context.Context, count int, store StoreFigures) error {
	if strings.TrimSpace(e.Markdown) == "" {
		return errors.New("no readable OCR content")
	}
	if err := e.Ranges.Validate(e.Markdown, count); err != nil {
		return err
	}
	if err := e.Corrections.Validate(count); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, crop := range e.Crops {
		if crop.Geometry.Page > count || !strings.Contains(e.Markdown, crop.Src) || seen[crop.Src] {
			return errors.New("invalid OCR image reference")
		}
		seen[crop.Src] = true
	}
	if e.spool == nil {
		return ctx.Err()
	}
	if _, err := e.spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return store(ctx, e.hashes, func(hash string) ([]byte, error) {
		png := make([]byte, e.sizes[hash])
		_, err := io.ReadFull(e.spool, png)
		return png, err
	})
}
