package inference

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"time"
)

func (c *Client) LegacyOCR() bool     { return c.ocr.legacy }
func (c *Client) OCRModel() string    { return c.ocr.model }
func (c *Client) OCRConcurrency() int { return c.concurrency }

// WithLegacyOCR redirects refresh jobs to a loopback provider without
// forwarding the configured OCR key.
func (c *Client) WithLegacyOCR(port uint16) *Client {
	next := *c
	next.ocr = endpoint{base: fmt.Sprintf("http://127.0.0.1:%d/v1/", port), legacy: true}
	return &next
}

// RequestLegacyOCR streams a multipart document. The caller owns the response body.
func (c *Client) RequestLegacyOCR(ctx context.Context, contentType string, body io.Reader) (*http.Response, error) {
	return c.ocr.send(ctx, "ocr", contentType, body)
}

// RecognizeRegion returns the transcribed region and whether token generation
// stopped at the requested limit.
func (c *Client) RecognizeRegion(ctx context.Context, png []byte, prompt string, tokens int, loopGuard bool) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 300*time.Second)
	defer cancel()
	body := map[string]any{"model": c.ocr.model, "stream": false, "temperature": 0, "max_tokens": tokens,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)}},
			map[string]string{"type": "text", "text": prompt},
		}}},
	}
	if loopGuard {
		body["frequency_penalty"] = 0.8
	}
	return c.ocr.chat(ctx, body)
}
