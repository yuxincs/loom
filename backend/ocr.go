package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Refresh can split a rejected PDF or rasterize a single page rather than
// submitting exactly the same undecodable scan again.
var errRejected = errors.New("unreadable scan or exceeds page or pixel limits")

// A successful result keeps the image locks until its caller has committed
// the text and all image references in one transaction.
type ocrResult struct {
	Markdown    string          `json:"markdown"`
	Ranges      pageRanges      `json:"page_ranges"`
	Corrections pageCorrections `json:"page_corrections"`
	Title       *string         `json:"title"`
	MetadataMS  *float64        `json:"metadata_ms"`
	Crops       []imageCrop     `json:"-"`
	Batch       *imageBatch     `json:"-"`
}

func (a *app) recognize(ctx context.Context, c *provider, data []byte, pages int) (*ocrResult, error) {
	mime := scanMIME(data)
	if mime == "" {
		return nil, errRejected
	}
	out := &ocrResult{}
	var err error
	if c.ocr.legacy {
		err = a.receiveLegacyOCR(ctx, c, mime, data, pages, out)
		// During a staggered migration a separate metadata provider may
		// already own title generation.
		if !c.metadata.legacy {
			out.Title, out.MetadataMS = nil, nil
		}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		source := extraction{ocrResult: out, pdf: mime == "application/pdf"}
		defer source.close()
		err = a.ocr.extract(ctx, c, data, pages, &source)
		if err == nil {
			err = source.checkpoint(ctx, a, pages)
		}
	}
	if err != nil {
		if out.Batch != nil {
			err = errors.Join(err, out.Batch.Close())
			notify(a.imageCleanup)
		}
		return nil, err
	}
	return out, nil
}

// Distinct PNGs are spooled once in first-occurrence order until every
// region succeeds. An unlinked scratch file cannot be orphaned by a crash.
type extraction struct {
	*ocrResult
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
	clockwise, deskew := e.Corrections.at(page)
	crop, err := recognizedCrop(src, hash, page, bbox, size, -float64(clockwise)-deskew)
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

func (e *extraction) checkpoint(ctx context.Context, a *app, pages int) error {
	if strings.TrimSpace(e.Markdown) == "" {
		return errors.New("no readable OCR content")
	}
	if err := e.Ranges.validate(e.Markdown, pages); err != nil {
		return err
	}
	if err := e.Corrections.validate(pages); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, crop := range e.Crops {
		if crop.Geometry.Page > pages || !strings.Contains(e.Markdown, crop.Src) || seen[crop.Src] {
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
	return e.storeFigures(ctx, a, e.hashes, func(hash string) ([]byte, error) {
		png := make([]byte, e.sizes[hash])
		_, err := io.ReadFull(e.spool, png)
		return png, err
	})
}

func (out *ocrResult) storeFigures(ctx context.Context, a *app, hashes []string, next func(string) ([]byte, error)) error {
	if len(hashes) == 0 {
		return ctx.Err()
	}
	batch, err := reserveImages(a.db, a.dir, hashes)
	if err != nil {
		return err
	}
	out.Batch = batch
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := next(hash)
		if err != nil {
			return err
		}
		if err = batch.put(a.db, hash, data); err != nil {
			return err
		}
	}
	return ctx.Err()
}
