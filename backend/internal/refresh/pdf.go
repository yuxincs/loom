package refresh

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/images"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/ocr"
	"github.com/yuxincs/loom/backend/internal/pages"
	"github.com/yuxincs/loom/backend/internal/processing"
)

const checkpointVersion = 6

func (t *extraction) add(markdown string, ranges pages.Ranges, corrections pages.Corrections, end int, elapsed, metadata float64) {
	t.ranges.AppendPages(&t.markdown, t.pages, strings.TrimSpace(markdown), ranges)
	t.corrections.AppendPages(corrections, t.pages, nil)
	t.pages = end
	t.ocrMS += elapsed
	t.metadataMS += metadata
}

// Only a complete, contiguous prefix for this source and model is reusable.
func (r *Service) restore(id int64, digest []byte, count int, model sql.NullString) (*extraction, error) {
	t := &extraction{}
	err := db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT version,source_sha256,start_page,end_page,markdown,ocr_ms,
            metadata_ms,page_ranges,page_corrections,ocr_model
            FROM ocr_refresh_parts WHERE document_id=? ORDER BY start_page`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var version, start, end int
			var hash []byte
			var raw, rawCorrections *string
			var text string
			var elapsed, metadata float64
			var used sql.NullString
			if err = rows.Scan(&version, &hash, &start, &end, &text, &elapsed, &metadata, &raw, &rawCorrections, &used); err != nil {
				return err
			}
			ranges, rangeErr := pages.RestoreRanges(raw, text, end-start)
			corrections, correctionErr := pages.RestoreCorrections(rawCorrections, end-start)
			if version != checkpointVersion || !bytes.Equal(digest, hash) || used != model || start != t.pages ||
				end <= start || end > count || strings.TrimSpace(text) == "" || math.IsInf(elapsed, 0) || math.IsInf(metadata, 0) ||
				rangeErr != nil || correctionErr != nil {
				if err = rows.Close(); err != nil {
					return err
				}
				t = &extraction{}
				return discardParts(tx, id)
			}
			t.add(text, ranges, corrections, end, elapsed, metadata)
		}
		return rows.Err()
	})
	return t, err
}

func (r *Service) recognizeSheet(ctx context.Context, c *inference.Client, j job, start int) (*processing.Result, error) {
	for _, dpi := range []int{216, 120} {
		png, err := j.raster(ctx, start, dpi)
		if err != nil {
			return nil, err
		}
		out, err := r.deps.Recognizer.Recognize(ctx, c, png, 1)
		code := ocrStatus(err)
		if dpi == 120 || code != 413 && code != 422 && code != 502 {
			return out, err
		}
	}
	return nil, ocr.ErrRejected
}

type part struct {
	id                int64
	model             sql.NullString
	digest            []byte
	start, end        int
	elapsed, metadata float64
}

func (r *Service) checkpointPart(p part, out *processing.Result) (bool, error) {
	if out.Batch != nil {
		defer out.Batch.Close()
	}
	var pending bool
	err := db.Transaction(r.deps.DB, func(tx *sql.Tx) error {
		var err error
		pending, err = db.Exists(tx, "SELECT 1 FROM ocr_refresh WHERE document_id=? AND state='pending'", p.id)
		if err != nil || !pending {
			return err
		}
		_, err = tx.Exec(`INSERT INTO ocr_refresh_parts(
            document_id,version,source_sha256,start_page,end_page,markdown,ocr_ms,metadata_ms,
            page_ranges,page_corrections,ocr_model) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			p.id, checkpointVersion, p.digest, p.start, p.end, out.Markdown, p.elapsed, p.metadata, db.NullableJSON(out.Ranges), db.NullableJSON(out.Corrections), p.model)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM document_images WHERE document_id=? AND stage_page>=?", p.id, p.start); err != nil {
			return err
		}
		return images.Insert(tx, p.id, &p.start, out.Crops)
	})
	return pending, err
}

func (r *Service) recognizePDF(ctx context.Context, c *inference.Client, j job, count int, digest []byte) (*extraction, error) {
	var model sql.NullString
	if !c.LegacyOCR() {
		model = sql.NullString{String: c.OCRModel(), Valid: true}
	}
	t, err := r.restore(j.id, digest, count, model)
	if err != nil {
		return nil, err
	}
	type section struct{ start, end int }
	stack := []section{{0, count}}
	started := time.Now()
	for len(stack) > 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		span := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		start, end := span.start, span.end
		if end <= t.pages {
			continue
		}
		var out *processing.Result
		if start >= t.pages {
			payload, err := j.section(ctx, count, start, end)
			if err != nil {
				return nil, err
			}
			if payload != nil {
				out, err = r.deps.Recognizer.Recognize(ctx, c, payload, end-start)
				if err != nil {
					switch ocrStatus(err) {
					case 413, 422, 502, 504:
					default:
						return nil, err
					}
				}
			}
		}
		if out == nil && end-start > 1 {
			mid := start + (end-start)/2
			stack = append(stack, section{mid, end}, section{start, mid})
			continue
		}
		if out == nil {
			out, err = r.recognizeSheet(ctx, c, j, start)
			if err != nil {
				return nil, err
			}
		}
		if t.pages != start {
			if out.Batch != nil {
				_ = out.Batch.Close()
			}
			return nil, errors.New("noncontiguous PDF pages")
		}
		p := part{id: j.id, model: model, digest: digest, start: start, end: end, elapsed: metrics.ElapsedMS(started)}
		if out.MetadataMS != nil {
			p.metadata = *out.MetadataMS
		}
		pending, err := r.checkpointPart(p, out)
		if err != nil || !pending {
			return nil, err
		}
		if start == 0 && end == count {
			t.title = out.Title
		}
		t.add(out.Markdown, out.Ranges, out.Corrections, end, p.elapsed, p.metadata)
		started = time.Now()
	}
	current, err := duplicates.Fingerprint(j.path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(digest, current) {
		if err = db.Transaction(r.deps.DB, func(tx *sql.Tx) error { return discardParts(tx, j.id) }); err != nil {
			return nil, err
		}
		return nil, errors.New("Source changed during recognition")
	}
	if t.pages != count {
		return nil, errors.New("incomplete PDF pages")
	}
	return t, nil
}
