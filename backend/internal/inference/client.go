// Package inference implements Loom’s private provider contract for model inference.
package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
)

type endpoint struct {
	base, token, model string
	legacy             bool
}

// Client holds an immutable snapshot of the model selection and credential
// scope for each request, even during concurrent settings changes.
type Client struct {
	ocr, metadata, embedding, rerank endpoint
	space                            embeddingSpace
	concurrency                      int
	logits                           bool
	smallBatches                     *atomic.Bool
	fixtureBase                      string
}

// Never forward credentials on redirects or through environment proxies.
// Never include a provider URL, payload or arbitrary error body in a log.
var inferenceHTTP = &http.Client{
	Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: 6 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 16, TLSHandshakeTimeout: 6 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       1900 * time.Second,
}

func (e endpoint) send(ctx context.Context, path, contentType string, body io.Reader) (*http.Response, error) {
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, body)
	if err != nil {
		return nil, &Error{Kind: "request"}
	}
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if path == "ocr" {
		req.Header.Set("Accept", "multipart/mixed")
	}
	resp, err := inferenceHTTP.Do(req)
	if err != nil {
		return nil, TransferError(ctx, err, "request")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, &Error{Kind: "status", Status: resp.StatusCode}
	}
	return resp, nil
}

func (e endpoint) request(ctx context.Context, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	resp, err := e.send(ctx, path, "application/json", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxResponse = 8 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return TransferError(ctx, err, "body")
	}
	if len(b) > maxResponse {
		return errors.New("Provider response too large")
	}
	if !utf8.Valid(b) || json.Unmarshal(b, out) != nil {
		return errProviderJSON
	}
	return nil
}

func (e endpoint) chat(ctx context.Context, body map[string]any) (string, bool, error) {
	var response, message jsonutil.Fields
	var choices []jsonutil.Fields
	var finish, content string
	if err := e.request(ctx, "chat/completions", body, &response); err != nil {
		return "", false, err
	}
	if !response.Read("choices", &choices) || len(choices) != 1 ||
		!choices[0].Read("message", &message) || !message.Read("content", &content) ||
		!choices[0].Read("finish_reason", &finish) {
		return "", false, errProviderJSON
	}
	if finish != "stop" && finish != "length" {
		return "", false, errors.New("Provider did not complete the requested text")
	}
	return content, finish == "length", nil
}
