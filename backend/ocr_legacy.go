package main

// The original provider returns a JSON document or a multipart manifest
// followed by the exact bytes of its distinct, SHA-256 addressed images.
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
)

// A complete but invalid response fails only the affected refresh job.
// Interrupted transfers leave the queue pending for a later retry.
var (
	errOCRJSON     = errors.New("Invalid OCR JSON response")
	errOCRResponse = errors.New("Invalid OCR response")
)

func (a *app) receiveLegacyOCR(ctx context.Context, c *provider, kind string, data []byte, pages int, out *ocrResult) error {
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
	resp, err := c.legacyOCR(ctx, form.FormDataContentType(), body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	responseType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return errOCRResponse
	}
	var parts *multipart.Reader
	var manifest []byte
	switch responseType {
	case "application/json":
		manifest, err = io.ReadAll(resp.Body)
		if err != nil {
			return providerTransferError(ctx, err, "body")
		}
	case "multipart/mixed":
		boundary := params["boundary"]
		if len(boundary) == 0 || len(boundary) > 70 {
			return errOCRResponse
		}
		parts = multipart.NewReader(resp.Body, boundary)
		manifest, err = readOCRPart(ctx, parts, "", 0)
		if err != nil {
			return err
		}
	default:
		return errOCRResponse
	}
	record := struct {
		*ocrResult
		Images map[string]json.RawMessage `json:"images"`
	}{out, make(map[string]json.RawMessage)}
	if !utf8.Valid(manifest) || json.Unmarshal(manifest, &record) != nil || record.Images == nil {
		return errOCRJSON
	}
	if out.Title == nil {
		return errOCRResponse
	}
	title := strings.TrimSpace(*out.Title)
	if title == "" || utf8.RuneCountInString(title) > 240 || strings.TrimSpace(out.Markdown) == "" ||
		out.MetadataMS != nil && *out.MetadataMS < 0 || out.Ranges.validate(out.Markdown, pages) != nil ||
		out.Corrections.validate(pages) != nil {
		return errOCRResponse
	}
	out.Title = &title
	out.Crops = parseCrops(out.Markdown, record.Images)
	if parts == nil {
		return nil
	}
	if len(out.Crops) != len(record.Images) {
		return errOCRResponse
	}
	sizes := make(map[string]int64)
	for i, crop := range out.Crops {
		var ref struct {
			SHA256 string `json:"sha256"`
			Bytes  int64  `json:"bytes"`
		}
		if json.Unmarshal(record.Images[crop.Src], &ref) != nil || !validImageHash(ref.SHA256) ||
			ref.Bytes <= 0 || crop.Geometry.Page > pages {
			return errOCRResponse
		}
		if n, ok := sizes[ref.SHA256]; ok && n != ref.Bytes {
			return errOCRResponse
		}
		out.Crops[i].SHA256 = ref.SHA256
		sizes[ref.SHA256] = ref.Bytes
	}
	err = out.storeFigures(ctx, a, slices.Sorted(maps.Keys(sizes)), func(hash string) ([]byte, error) {
		return readOCRPart(ctx, parts, hash, sizes[hash])
	})
	if err != nil {
		return err
	}
	if _, err := parts.NextRawPart(); err == nil {
		return errOCRResponse
	} else if err != io.EOF {
		return providerTransferError(ctx, err, "decode")
	}
	return nil
}

// Don't propagate MIME parser errors. They may carry provider-supplied
// field names, credentials or URLs. Never preallocate from a remote length.
func readOCRPart(ctx context.Context, parts *multipart.Reader, hash string, size int64) ([]byte, error) {
	field, err := parts.NextRawPart()
	if err == io.EOF {
		return nil, errOCRResponse
	}
	if err != nil {
		return nil, providerTransferError(ctx, err, "decode")
	}
	h := field.Header
	if len(h.Values("Content-Type")) != 1 || len(h.Values("Content-Length")) != 1 {
		return nil, errOCRResponse
	}
	length, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	if err != nil || length <= 0 || length == math.MaxInt64 {
		return nil, errOCRResponse
	}
	if hash == "" {
		if h.Get("Content-Type") != "application/json" || len(h.Values("Content-ID")) != 0 {
			return nil, errOCRResponse
		}
	} else if h.Get("Content-Type") != "image/png" || length != size ||
		len(h.Values("Content-ID")) != 1 || h.Get("Content-ID") != "<"+hash+">" {
		return nil, errOCRResponse
	}
	data, err := io.ReadAll(io.LimitReader(field, length+1))
	if err != nil {
		return nil, providerTransferError(ctx, err, "decode")
	}
	if int64(len(data)) != length {
		return nil, errOCRResponse
	}
	return data, nil
}
