package inference

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/vector"
)

const (
	defaultEmbedding = "qwen3-embedding-0.6b"
	qwenQuery        = "Instruct: Given a search query, retrieve relevant documents that answer the query\nQuery: "
)

type embeddingSpace struct {
	vector.Model
	identity, query, passage string
}

type modelRole struct {
	name     string
	endpoint *endpoint
	fallback string
	optional bool
	override *string
}

// Use the same role order and rules when loading defaults, applying overrides
// and reporting which roles are managed by a legacy provider.
func (c *Client) roles(input Overrides) []modelRole {
	var embedding, rerank *string
	if input.Embedding != nil {
		embedding = &input.Embedding.Model
	}
	if input.Rerank != nil {
		rerank = &input.Rerank.Model
	}
	return []modelRole{
		{"ocr", &c.ocr, "minicpm-ocr", false, input.OCR},
		{"metadata", &c.metadata, "", true, input.Metadata},
		{"embedding", &c.embedding, defaultEmbedding, false, embedding},
		{"rerank", &c.rerank, "bge-reranker-v2-m3", true, rerank},
	}
}

// Only omitted settings inherit defaults. An explicit empty string can
// disable a model or clear a prefix.
func valueOr[T any](value *T, fallback T) T {
	if value != nil {
		return *value
	}
	return fallback
}

func optionalEnv(name string) *string {
	value, ok := os.LookupEnv(name)
	if !ok {
		return nil
	}
	return &value
}

func checkName(name string, optional bool) error {
	if optional && name == "" {
		return nil
	}
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" || len(name) > 512 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return errors.New("Invalid model identifier")
	}
	return nil
}

func (e embeddingSelection) resolve(defaults *Client) (embeddingSpace, error) {
	var out embeddingSpace
	// Prefix limits apply to saved overrides, not deployment defaults.
	if defaults != nil {
		for _, prefix := range []*string{e.Query, e.Passage} {
			if prefix != nil && (len(*prefix) > 4096 || strings.ContainsRune(*prefix, '\x00')) {
				return out, errors.New("Embedding prefixes must contain at most 4096 bytes and no NUL")
			}
		}
	}
	if defaults != nil && e.Model == defaults.embedding.model {
		out = defaults.space
	} else {
		alias := strings.ToLower(e.Model)
		out.Dimensions = 2560
		if alias == defaultEmbedding || alias == "qwen3-embedding:0.6b" {
			out.Dimensions = 1024
		}
		out.identity = e.Model + "/l2-v1"
		if strings.Contains(alias, "qwen3-embedding") {
			out.query = qwenQuery
			out.identity = e.Model + "/last-l2-v1"
		}
	}
	out.Dimensions = valueOr(e.Dimensions, out.Dimensions)
	if out.Dimensions < 1 || out.Dimensions > 65536 {
		return out, errors.New("Expected 1 to 65536 embedding dimensions")
	}
	out.query = valueOr(e.Query, out.query)
	out.passage = valueOr(e.Passage, out.passage)
	if !utf8.ValidString(out.passage) || !utf8.ValidString(out.query) {
		return out, errors.New("Invalid UTF-8 in embedding prefix")
	}
	if e.Identity != nil {
		if err := checkName(*e.Identity, false); err != nil {
			return out, err
		}
		out.identity = *e.Identity
	}
	out.ID = out.identity
	if out.passage != "" {
		out.ID += fmt.Sprintf("/prefix-%x", sha256.Sum256([]byte(out.passage)))
	}
	return out, nil
}

func providerURL(raw, name string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/") + "/")
	if err != nil || !utf8.ValidString(raw) || strings.ContainsAny(raw, "?#") || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return "", fmt.Errorf("%s must be an HTTP(S) base URL without credentials, query or fragment", name)
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", fmt.Errorf("Invalid port in %s", name)
		}
	}
	if fixtureBuild && (u.Scheme != "http" || u.Hostname() != "127.0.0.1") {
		return "", errors.New("Fixtures require an isolated loopback model endpoint")
	}
	return u.String(), nil
}

func providerKey(value string) (string, error) {
	if strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 || !utf8.ValidString(value) {
		return "", errors.New("Invalid provider API key")
	}
	return value, nil
}

// Load reads the deployment endpoints, credentials and default models.
// Each role-specific URL starts with an independent credential scope.
func Load() (*Client, error) {
	common, haveCommon := os.LookupEnv("LOOM_INFERENCE_URL")
	legacyURL, haveLegacy := os.LookupEnv("LOOM_AI_URL")
	legacy := !haveCommon && haveLegacy
	name := "LOOM_INFERENCE_URL"
	if legacy {
		common, name = legacyURL, "LOOM_AI_URL"
	} else if !haveCommon {
		common = "http://127.0.0.1:8080/v1"
	}
	base, err := providerURL(common, name)
	if err != nil {
		return nil, err
	}
	if legacy {
		base += "v1/"
	}
	shared, err := providerKey(os.Getenv("LOOM_INFERENCE_API_KEY"))
	if err != nil {
		return nil, err
	}
	c := &Client{smallBatches: &atomic.Bool{}, fixtureBase: base}
	for _, role := range c.roles(Overrides{}) {
		key := "LOOM_" + strings.ToUpper(role.name) + "_"
		e := role.endpoint
		e.base, e.legacy, e.token = base, legacy, shared
		if override, ok := os.LookupEnv(key + "URL"); ok {
			e.base, err = providerURL(override, key+"URL")
			if err != nil {
				return nil, err
			}
			e.legacy, e.token = false, ""
		}
		if token, ok := os.LookupEnv(key + "API_KEY"); ok {
			e.token, err = providerKey(token)
			if err != nil {
				return nil, err
			}
		}
		e.model = valueOr(optionalEnv(key+"MODEL"), role.fallback)
		if err = checkName(e.model, role.optional); err != nil {
			return nil, err
		}
	}
	spec := embeddingSelection{
		Model:    c.embedding.model,
		Identity: optionalEnv("LOOM_EMBEDDING_ID"),
		Query:    optionalEnv("LOOM_EMBEDDING_QUERY_PREFIX"),
		Passage:  optionalEnv("LOOM_EMBEDDING_PASSAGE_PREFIX"),
	}
	if value, ok := os.LookupEnv("LOOM_EMBEDDING_DIMENSIONS"); ok {
		n, err := strconv.Atoi(value)
		if err != nil {
			return nil, errors.New("Invalid LOOM_EMBEDDING_DIMENSIONS")
		}
		spec.Dimensions = &n
	}
	c.space, err = spec.resolve(nil)
	if err != nil {
		return nil, err
	}
	c.concurrency, err = strconv.Atoi(valueOr(optionalEnv("LOOM_OCR_CONCURRENCY"), "1"))
	if err != nil || c.concurrency < 1 || c.concurrency > 64 {
		return nil, errors.New("Invalid LOOM_OCR_CONCURRENCY")
	}
	c.logits = c.rerank.legacy
	if score, ok := os.LookupEnv("LOOM_RERANK_SCORE"); ok {
		if score != "probability" && score != "logit" {
			return nil, errors.New("LOOM_RERANK_SCORE must be probability or logit")
		}
		c.logits = score == "logit"
	}
	return c, nil
}

// SelectModels builds a client from the deployment defaults and a saved or
// requested selection. Loading tolerates overrides for newly legacy roles.
func (defaults *Client) SelectModels(input Overrides, loading bool) (*Client, error) {
	c := *defaults
	for _, role := range c.roles(input) {
		e := role.endpoint
		if role.override == nil || loading && e.legacy {
			continue
		}
		if e.legacy {
			return nil, errors.New("Legacy providers select their own models")
		}
		if err := checkName(*role.override, role.optional); err != nil {
			return nil, err
		}
		e.model = *role.override
		switch e {
		case &c.embedding:
			space, err := input.Embedding.resolve(defaults)
			if err != nil {
				return nil, err
			}
			c.space = space
		case &c.rerank:
			if score := input.Rerank.Score; score != nil {
				c.logits = *score == "logit"
			}
		}
	}
	return &c, nil
}

// WithPrevious preserves a reranker's learned batch size across changes to
// other roles. A changed reranker also requires restarting collection jobs.
func (c *Client) WithPrevious(previous *Client) (*Client, bool) {
	next := *c
	changed := previous.rerank.model != c.rerank.model || previous.logits != c.logits
	if changed {
		next.smallBatches = &atomic.Bool{}
	} else {
		next.smallBatches = previous.smallBatches
	}
	return &next, changed
}
