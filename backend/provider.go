package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// Each request uses one immutable snapshot of the model selection and its
// credential scope, including during a concurrent settings change.
type endpoint struct {
	base, token, model string
	legacy             bool
}
type provider struct {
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

type providerError struct {
	status int
	kind   string
}

func (e *providerError) Error() string {
	switch e.kind {
	case "status":
		return fmt.Sprintf("Provider returned HTTP %d", e.status)
	case "timeout":
		return "Provider request timed out"
	case "connect":
		return "Provider connection failed"
	case "body", "transport":
		return "Provider transfer failed"
	case "decode":
		return "Could not decode provider response"
	default:
		return "Provider request failed"
	}
}

var errProviderJSON = errors.New("Invalid provider JSON response")

// Deadlines can expire after the response headers have arrived. Classify
// failures at either stage without retaining endpoint or response details.
func providerTransferError(ctx context.Context, err error, kind string) error {
	var netErr net.Error
	var op *net.OpError
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return context.Canceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		kind = "timeout"
	case errors.As(err, &op) && op.Op == "dial":
		kind = "connect"
	}
	return &providerError{kind: kind}
}

func (e endpoint) send(ctx context.Context, path, contentType string, body io.Reader) (*http.Response, error) {
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, body)
	if err != nil {
		return nil, &providerError{kind: "request"}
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
		return nil, providerTransferError(ctx, err, "request")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, &providerError{kind: "status", status: resp.StatusCode}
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
		return providerTransferError(ctx, err, "body")
	}
	if len(b) > maxResponse {
		return errors.New("Provider response too large")
	}
	if !utf8.Valid(b) || json.Unmarshal(b, out) != nil {
		return errProviderJSON
	}
	return nil
}

func (c *provider) legacyOCR(ctx context.Context, contentType string, body io.Reader) (*http.Response, error) {
	return c.ocr.send(ctx, "ocr", contentType, body)
}

func (e endpoint) chat(ctx context.Context, body map[string]any) (string, bool, error) {
	var response, message jsonFields
	var choices []jsonFields
	var finish, content string
	if err := e.request(ctx, "chat/completions", body, &response); err != nil {
		return "", false, err
	}
	if !response.read("choices", &choices) || len(choices) != 1 ||
		!choices[0].read("message", &message) || !message.read("content", &content) ||
		!choices[0].read("finish_reason", &finish) {
		return "", false, errProviderJSON
	}
	if finish != "stop" && finish != "length" {
		return "", false, errors.New("Provider did not complete the requested text")
	}
	return content, finish == "length", nil
}

func (c *provider) recognizeRegion(ctx context.Context, png []byte, prompt string, tokens int, loopGuard bool) (string, bool, error) {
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

func bytePrefix(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

func (c *provider) localMetadata() bool { return !c.metadata.legacy && c.metadata.model == "" }

func (c *provider) title(ctx context.Context, markdown string) (string, error) {
	text := strings.TrimSpace(markdown)
	if text == "" {
		return "Untitled", nil
	}
	if c.localMetadata() {
		return localTitle(text)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var result jsonFields
	if c.metadata.legacy {
		const limit = 8 << 20
		excerpt := bytePrefix(text, limit)
		for {
			data, _ := json.Marshal(map[string]string{"content": excerpt})
			if len(data) <= limit {
				if err := c.metadata.request(ctx, "title", json.RawMessage(data), &result); err != nil {
					return "", err
				}
				break
			}
			excerpt = bytePrefix(excerpt, len(excerpt)/2)
		}
	} else {
		content, partial, err := c.metadata.chat(ctx, titleRequest(c.metadata.model, text))
		if err != nil {
			return "", err
		}
		if partial {
			return "", errors.New("Truncated title response")
		}
		if json.Unmarshal([]byte(content), &result) != nil {
			return "", errors.New("Invalid title response")
		}
	}
	var title string
	if !result.read("title", &title) {
		return "", errors.New("Invalid title response")
	}
	title = strings.TrimSpace(title)
	if title == "" || utf8.RuneCountInString(title) > 240 || strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return "", errors.New("Invalid generated title")
	}
	return title, nil
}

type vectorModel struct {
	ID         string `json:"model_id"`
	Dimensions int    `json:"dimensions"`
}

func (c *provider) configuredModel() *vectorModel {
	if c.embedding.legacy {
		return nil
	}
	return &c.space.vectorModel
}

func (c *provider) discover(ctx context.Context) (*vectorModel, error) {
	if model := c.configuredModel(); model != nil {
		return model, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var response jsonFields
	if err := c.embedding.request(ctx, "embeddings/model", nil, &response); err != nil {
		return nil, err
	}
	var m vectorModel
	if !response.read("model_id", &m.ID) || !response.read("dimensions", &m.Dimensions) ||
		strings.TrimSpace(m.ID) == "" || m.Dimensions < 1 || m.Dimensions > math.MaxInt/4 {
		return nil, errors.New("Invalid embedding model identity")
	}
	return &m, nil
}

type vector []float32

func (v *vector) UnmarshalJSON(raw []byte) error {
	// encoding/json accepts null as a float32 zero. A numeric array cannot
	// contain this token anywhere, even when its width and norm look valid.
	if bytes.Contains(raw, []byte("null")) {
		return errProviderJSON
	}
	return json.Unmarshal(raw, (*[]float32)(v))
}

type embedding struct {
	ID     string
	Values vector
}

func (c *provider) embed(ctx context.Context, text string, query bool) (embedding, error) {
	var result embedding
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 1500 {
		return result, errors.New("Invalid embedding input")
	}
	if !query {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
	}
	var response jsonFields
	if c.embedding.legacy {
		if err := c.embedding.request(ctx, "embeddings", map[string]any{"content": text, "query": query}, &response); err != nil {
			return result, err
		}
		if !response.read("model_id", &result.ID) || !response.read("embedding", &result.Values) {
			return result, errProviderJSON
		}
	} else {
		prefix := c.space.passage
		if query {
			prefix = c.space.query
		}
		body := map[string]string{"model": c.embedding.model, "input": prefix + text, "encoding_format": "float"}
		if err := c.embedding.request(ctx, "embeddings", body, &response); err != nil {
			return result, err
		}
		var model *string
		if raw := response["model"]; raw != nil && (json.Unmarshal(raw, &model) != nil || model != nil && *model != c.embedding.model) {
			return result, errors.New("Embedding provider returned a different model")
		}
		var data []jsonFields
		var index int
		if !response.read("data", &data) || len(data) != 1 ||
			!data[0].read("index", &index) || index != 0 ||
			!data[0].read("embedding", &result.Values) || len(result.Values) != c.space.Dimensions {
			return result, errors.New("Unexpected embedding dimension or index")
		}
		result.ID = c.space.ID
	}
	var norm float64
	for _, v := range result.Values {
		norm += float64(v) * float64(v)
	}
	norm = math.Sqrt(norm)
	if strings.TrimSpace(result.ID) == "" || norm == 0 || math.IsInf(norm, 0) || math.IsNaN(norm) {
		return result, errors.New("Invalid embedding")
	}
	for i, v := range result.Values {
		result.Values[i] = float32(float64(v) / norm)
	}
	return result, nil
}

func (c *provider) scores(ctx context.Context, query string, docs []string) ([]float64, error) {
	if c.rerank.model == "" {
		return nil, errors.New("Reranking is disabled")
	}
	const small = 10
	if len(docs) <= small {
		return c.rankBatch(ctx, query, docs)
	}
	if !c.rerank.legacy && !c.smallBatches.Load() {
		result, err := c.rankBatch(ctx, query, docs)
		var p *providerError
		if !errors.As(err, &p) || (p.status != 400 && p.status != 413 && p.status != 422) {
			return result, err
		}
	}
	var scores []float64
	for batch := range slices.Chunk(docs, small) {
		part, err := c.rankBatch(ctx, query, batch)
		if err != nil {
			return nil, err
		}
		scores = append(scores, part...)
	}
	c.smallBatches.Store(true)
	return scores, nil
}

func (c *provider) rankBatch(ctx context.Context, query string, docs []string) ([]float64, error) {
	body := map[string]any{"query": query, "documents": docs}
	if !c.rerank.legacy {
		body["model"] = c.rerank.model
	}
	var response jsonFields
	if err := c.rerank.request(ctx, "rerank", body, &response); err != nil {
		return nil, err
	}
	var results []jsonFields
	if !response.read("results", &results) || len(results) != len(docs) {
		return nil, errors.New("Missing reranker scores")
	}
	scoreKey := "relevance_score"
	if c.rerank.legacy {
		scoreKey = "score"
	}
	scores := make([]float64, len(docs))
	seen := make([]bool, len(docs))
	for _, hit := range results {
		var i int
		var v float64
		if !hit.read(scoreKey, &v) {
			return nil, errors.New("Missing relevance score")
		}
		if !hit.read("index", &i) || i < 0 || i >= len(docs) {
			return nil, errors.New("Invalid reranker result")
		}
		if seen[i] {
			return nil, errors.New("Duplicate reranker index")
		}
		seen[i] = true
		if !c.logits {
			switch {
			case v < 0 || v > 1:
				return nil, errors.New("Invalid reranker probability")
			case v == 0:
				v = -math.MaxFloat64
			case v == 1:
				v = math.MaxFloat64
			default:
				v = math.Log(v) - math.Log1p(-v)
			}
		}
		scores[i] = v
	}
	return scores, ctx.Err()
}
