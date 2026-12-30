// Package processing coordinates OCR and the durable storage of extracted figures.
package processing

import (
	"context"
	"errors"

	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/ocr"
)

// Result holds image reservations until the transaction referencing the figures completes.
type Result struct {
	*ocr.Result
	Batch *images.Batch
}

// Recognizer shares the native sessions across uploads and reprocessing.
type Recognizer struct {
	engine *ocr.Engine
	images *images.Store
}

func NewRecognizer(store *images.Store, engine *ocr.Engine) *Recognizer {
	return &Recognizer{images: store, engine: engine}
}

func (r *Recognizer) Close() { r.engine.Close() }

func (r *Recognizer) Recognize(ctx context.Context, c *inference.Client, data []byte, pages int) (*Result, error) {
	var batch *images.Batch
	result, err := r.engine.Recognize(ctx, c, data, pages, func(ctx context.Context, hashes []string, next func(string) ([]byte, error)) error {
		var err error
		batch, err = r.images.StoreFigures(ctx, hashes, next)
		return err
	})
	if err != nil {
		if batch != nil {
			err = errors.Join(err, batch.Close())
			r.images.Wake()
		}
		return nil, err
	}
	return &Result{Result: result, Batch: batch}, nil
}
