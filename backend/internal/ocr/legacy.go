package ocr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"mime"
	"mime/multipart"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/figure"
	"github.com/yuxincs/loom/backend/internal/inference"
)

// A complete but invalid response fails only the affected refresh job.
// Interrupted transfers leave the queue pending for a later retry.
var (
	ErrJSON     = errors.New("Invalid OCR JSON response")
	errResponse = errors.New("Invalid OCR response")
)

// The original provider returns a JSON document or a multipart manifest
// followed by the exact bytes of its distinct, SHA-256 addressed images.
func receiveLegacyOCR(ctx context.Context, c *inference.Client, kind string, data []byte, pages int, out *Result, store StoreFigures) error {
	filename := map[string]string{"application/pdf": "scan.pdf", "image/png": "scan.png", "image/jpeg": "scan.jpg"}[kind]
	var envelope bytes.Buffer
	form := multipart.NewWriter(&envelope)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": filename}))
	header.Set("Content-Type", kind)
	if _, err := form.CreatePart(header); err != nil {
		return err
	}
	before := envelope.Len()
	if err := form.Close(); err != nil {
		return err
	}
	// Keep the original upload as a separate reader, avoiding a second copy.
	body := io.MultiReader(bytes.NewReader(envelope.Bytes()[:before]), bytes.NewReader(data), bytes.NewReader(envelope.Bytes()[before:]))
	resp, err := c.RequestLegacyOCR(ctx, form.FormDataContentType(), body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	responseType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return errResponse
	}
	var parts *multipart.Reader
	var manifest []byte
	switch responseType {
	case "application/json":
		manifest, err = io.ReadAll(resp.Body)
		if err != nil {
			return inference.TransferError(ctx, err, "body")
		}
	case "multipart/mixed":
		boundary := params["boundary"]
		if len(boundary) == 0 || len(boundary) > 70 {
			return errResponse
		}
		parts = multipart.NewReader(resp.Body, boundary)
		manifest, err = readOCRPart(ctx, parts, "", 0)
		if err != nil {
			return err
		}
	default:
		return errResponse
	}
	record := struct {
		*Result
		Images map[string]json.RawMessage `json:"images"`
	}{out, make(map[string]json.RawMessage)}
	if !utf8.Valid(manifest) || json.Unmarshal(manifest, &record) != nil || record.Images == nil {
		return ErrJSON
	}
	if out.Title == nil {
		return errResponse
	}
	title := strings.TrimSpace(*out.Title)
	if title == "" || utf8.RuneCountInString(title) > 240 || strings.TrimSpace(out.Markdown) == "" ||
		out.MetadataMS != nil && *out.MetadataMS < 0 || out.Ranges.Validate(out.Markdown, pages) != nil ||
		out.Corrections.Validate(pages) != nil {
		return errResponse
	}
	out.Title = &title
	out.Crops = figure.Parse(out.Markdown, record.Images)
	if parts == nil {
		return nil
	}
	if len(out.Crops) != len(record.Images) {
		return errResponse
	}
	sizes := make(map[string]int64)
	for i, crop := range out.Crops {
		var ref struct {
			SHA256 string `json:"sha256"`
			Bytes  int64  `json:"bytes"`
		}
		if json.Unmarshal(record.Images[crop.Src], &ref) != nil || !figure.ValidHash(ref.SHA256) ||
			ref.Bytes <= 0 || crop.Geometry.Page > pages {
			return errResponse
		}
		if n, ok := sizes[ref.SHA256]; ok && n != ref.Bytes {
			return errResponse
		}
		out.Crops[i].SHA256 = ref.SHA256
		sizes[ref.SHA256] = ref.Bytes
	}
	if len(sizes) > 0 {
		err = store(ctx, slices.Sorted(maps.Keys(sizes)), func(hash string) ([]byte, error) {
			return readOCRPart(ctx, parts, hash, sizes[hash])
		})
	} else {
		err = ctx.Err()
	}
	if err != nil {
		return err
	}
	if _, err := parts.NextRawPart(); err == nil {
		return errResponse
	} else if err != io.EOF {
		return inference.TransferError(ctx, err, "decode")
	}
	return nil
}

// Don't propagate MIME parser errors. They may carry provider-supplied
// field names, credentials or URLs. Never preallocate from a remote length.
func readOCRPart(ctx context.Context, parts *multipart.Reader, hash string, size int64) ([]byte, error) {
	field, err := parts.NextRawPart()
	if err == io.EOF {
		return nil, errResponse
	}
	if err != nil {
		return nil, inference.TransferError(ctx, err, "decode")
	}
	h := field.Header
	if len(h.Values("Content-Type")) != 1 || len(h.Values("Content-Length")) != 1 {
		return nil, errResponse
	}
	length, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	if err != nil || length <= 0 || length == math.MaxInt64 {
		return nil, errResponse
	}
	if hash == "" {
		if h.Get("Content-Type") != "application/json" || len(h.Values("Content-ID")) != 0 {
			return nil, errResponse
		}
	} else if h.Get("Content-Type") != "image/png" || length != size ||
		len(h.Values("Content-ID")) != 1 || h.Get("Content-ID") != "<"+hash+">" {
		return nil, errResponse
	}
	data, err := io.ReadAll(io.LimitReader(field, length+1))
	if err != nil {
		return nil, inference.TransferError(ctx, err, "decode")
	}
	if int64(len(data)) != length {
		return nil, errResponse
	}
	return data, nil
}
