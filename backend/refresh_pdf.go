package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
)

const refreshVersion = 6

func (t *refreshText) add(markdown string, ranges pageRanges, corrections pageCorrections, end int, elapsed, metadata float64) {
	t.ranges.appendPages(&t.markdown, t.pages, strings.TrimSpace(markdown), ranges)
	t.corrections.appendPages(corrections, t.pages, nil)
	t.pages = end
	t.ocrMS += elapsed
	t.metadataMS += metadata
}

// Only a complete, contiguous prefix for this source and model is reusable.
func (a *app) restoreRefresh(id int64, digest []byte, pages int, model sql.NullString) (*refreshText, error) {
	t := &refreshText{}
	err := transaction(a.db, func(tx *sql.Tx) error {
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
			ranges, rangeErr := restorePageRanges(raw, text, end-start)
			corrections, correctionErr := restoreCorrections(rawCorrections, end-start)
			if version != refreshVersion || !bytes.Equal(digest, hash) || used != model || start != t.pages ||
				end <= start || end > pages || strings.TrimSpace(text) == "" || math.IsInf(elapsed, 0) || math.IsInf(metadata, 0) ||
				rangeErr != nil || correctionErr != nil {
				if err = rows.Close(); err != nil {
					return err
				}
				t = &refreshText{}
				return discardParts(tx, id)
			}
			t.add(text, ranges, corrections, end, elapsed, metadata)
		}
		return rows.Err()
	})
	return t, err
}

func (a *app) recognizeSheet(ctx context.Context, c *provider, j refreshJob, start int) (*ocrResult, error) {
	for _, dpi := range []int{216, 120} {
		png, err := j.raster(ctx, start, dpi)
		if err != nil {
			return nil, err
		}
		out, err := a.recognize(ctx, c, png, 1)
		code := ocrStatus(err)
		if dpi == 120 || code != 413 && code != 422 && code != 502 {
			return out, err
		}
	}
	return nil, errRejected
}

type refreshPart struct {
	id                int64
	model             sql.NullString
	digest            []byte
	start, end        int
	elapsed, metadata float64
}

func (a *app) checkpointPart(p refreshPart, out *ocrResult) (bool, error) {
	if out.Batch != nil {
		defer out.Batch.Close()
	}
	var pending bool
	err := transaction(a.db, func(tx *sql.Tx) error {
		var err error
		pending, err = exists(tx, "SELECT 1 FROM ocr_refresh WHERE document_id=? AND state='pending'", p.id)
		if err != nil || !pending {
			return err
		}
		_, err = tx.Exec(`INSERT INTO ocr_refresh_parts(
            document_id,version,source_sha256,start_page,end_page,markdown,ocr_ms,metadata_ms,
            page_ranges,page_corrections,ocr_model) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			p.id, refreshVersion, p.digest, p.start, p.end, out.Markdown, p.elapsed, p.metadata, nullableJSON(out.Ranges), nullableJSON(out.Corrections), p.model)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM document_images WHERE document_id=? AND stage_page>=?", p.id, p.start); err != nil {
			return err
		}
		return insertImages(tx, p.id, &p.start, out.Crops)
	})
	return pending, err
}

func (a *app) recognizePDF(ctx context.Context, c *provider, j refreshJob, pages int, digest []byte) (*refreshText, error) {
	var model sql.NullString
	if !c.ocr.legacy {
		model = sql.NullString{String: c.ocr.model, Valid: true}
	}
	t, err := a.restoreRefresh(j.id, digest, pages, model)
	if err != nil {
		return nil, err
	}
	type section struct{ start, end int }
	stack := []section{{0, pages}}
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
		var out *ocrResult
		if start >= t.pages {
			payload, err := j.section(ctx, pages, start, end)
			if err != nil {
				return nil, err
			}
			if payload != nil {
				out, err = a.recognize(ctx, c, payload, end-start)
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
			out, err = a.recognizeSheet(ctx, c, j, start)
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
		p := refreshPart{id: j.id, model: model, digest: digest, start: start, end: end, elapsed: elapsedMS(started)}
		if out.MetadataMS != nil {
			p.metadata = *out.MetadataMS
		}
		pending, err := a.checkpointPart(p, out)
		if err != nil || !pending {
			return nil, err
		}
		if start == 0 && end == pages {
			t.title = out.Title
		}
		t.add(out.Markdown, out.Ranges, out.Corrections, end, p.elapsed, p.metadata)
		started = time.Now()
	}
	current, err := fingerprint(j.path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(digest, current) {
		if err = transaction(a.db, func(tx *sql.Tx) error { return discardParts(tx, j.id) }); err != nil {
			return nil, err
		}
		return nil, errors.New("Source changed during recognition")
	}
	if t.pages != pages {
		return nil, errors.New("incomplete PDF pages")
	}
	return t, nil
}
