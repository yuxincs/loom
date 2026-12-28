package main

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
)

const (
	defaultEmbedding = "qwen3-embedding-0.6b"
	qwenQuery        = "Instruct: Given a search query, retrieve relevant documents that answer the query\nQuery: "
)

// Only the model selection is stored in SQLite. Provider addresses and keys
// are deployment configuration and can never be set by an API request.
type overrides struct {
	OCR       *string             `json:"ocr,omitempty"`
	Metadata  *string             `json:"metadata,omitempty"`
	Embedding *embeddingSelection `json:"embedding,omitempty"`
	Rerank    *rerankSelection    `json:"rerank,omitempty"`
}
type embeddingSelection struct {
	Model      string  `json:"model"`
	Dimensions *int    `json:"dimensions,omitempty"`
	Identity   *string `json:"identity,omitempty"`
	Query      *string `json:"query_prefix,omitempty"`
	Passage    *string `json:"passage_prefix,omitempty"`
}
type rerankSelection struct {
	Model string  `json:"model"`
	Score *string `json:"score,omitempty"`
}
type embeddingSpace struct {
	vectorModel
	identity, query, passage string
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

func (e embeddingSelection) resolve(defaults *embeddingSpace) (embeddingSpace, error) {
	alias := strings.ToLower(e.Model)
	qwen3 := strings.Contains(alias, "qwen3-embedding")
	var out embeddingSpace
	out.Dimensions = 2560
	if alias == defaultEmbedding || alias == "qwen3-embedding:0.6b" {
		out.Dimensions = 1024
	}
	out.identity = e.Model + "/l2-v1"
	if qwen3 {
		out.query = qwenQuery
		out.identity = e.Model + "/last-l2-v1"
	}
	if defaults != nil {
		out = *defaults
	}
	if e.Dimensions != nil {
		out.Dimensions = *e.Dimensions
	}
	if out.Dimensions < 1 || out.Dimensions > 65536 {
		return out, errors.New("Expected 1 to 65536 embedding dimensions")
	}
	if e.Query != nil {
		out.query = *e.Query
	}
	if e.Passage != nil {
		out.passage = *e.Passage
	}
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

func loadProvider() (*provider, error) {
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
	c := &provider{smallBatches: &atomic.Bool{}, fixtureBase: base}
	for _, role := range []struct {
		e           *endpoint
		name, model string
	}{
		{&c.ocr, "OCR", "minicpm-ocr"}, {&c.metadata, "METADATA", ""},
		{&c.embedding, "EMBEDDING", defaultEmbedding}, {&c.rerank, "RERANK", "bge-reranker-v2-m3"},
	} {
		key := "LOOM_" + role.name + "_"
		e := role.e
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
		e.model = env(key+"MODEL", role.model)
		if err = checkName(e.model, e == &c.metadata || e == &c.rerank); err != nil {
			return nil, err
		}
	}
	spec := embeddingSelection{Model: c.embedding.model, Identity: optionalEnv("LOOM_EMBEDDING_ID"), Query: optionalEnv("LOOM_EMBEDDING_QUERY_PREFIX"), Passage: optionalEnv("LOOM_EMBEDDING_PASSAGE_PREFIX")}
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
	c.concurrency, err = strconv.Atoi(env("LOOM_OCR_CONCURRENCY", "1"))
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

func (defaults *provider) selectModels(input overrides, loading bool) (*provider, error) {
	c := *defaults
	apply := func(e *endpoint, name *string, optional bool) error {
		if name == nil {
			return nil
		}
		if e.legacy {
			if loading {
				return nil
			}
			return errors.New("Legacy providers select their own models")
		}
		if err := checkName(*name, optional); err != nil {
			return err
		}
		e.model = *name
		return nil
	}
	if err := apply(&c.ocr, input.OCR, false); err != nil {
		return nil, err
	}
	if err := apply(&c.metadata, input.Metadata, true); err != nil {
		return nil, err
	}
	if spec := input.Embedding; spec != nil {
		if err := apply(&c.embedding, &spec.Model, false); err != nil {
			return nil, err
		}
		if !c.embedding.legacy {
			for _, prefix := range []*string{spec.Query, spec.Passage} {
				if prefix != nil && (len(*prefix) > 4096 || strings.ContainsRune(*prefix, '\x00')) {
					return nil, errors.New("Embedding prefixes must contain at most 4096 bytes and no NUL")
				}
			}
			var base *embeddingSpace
			if c.embedding.model == defaults.embedding.model {
				base = &defaults.space
			}
			var err error
			c.space, err = spec.resolve(base)
			if err != nil {
				return nil, err
			}
		}
	}
	if spec := input.Rerank; spec != nil {
		if err := apply(&c.rerank, &spec.Model, true); err != nil {
			return nil, err
		}
		if !c.rerank.legacy && spec.Score != nil {
			c.logits = *spec.Score == "logit"
		}
	}
	return &c, nil
}

func (c *provider) settings(input overrides) map[string]any {
	score := "probability"
	if c.logits {
		score = "logit"
	}
	effective := map[string]any{
		"ocr": c.ocr.model, "metadata": c.metadata.model,
		"embedding": map[string]any{"model": c.embedding.model, "dimensions": c.space.Dimensions, "model_id": c.space.ID, "query_prefix": c.space.query, "passage_prefix": c.space.passage},
		"rerank":    map[string]string{"model": c.rerank.model, "score": score},
	}
	legacy := []string{}
	for _, item := range []struct {
		name string
		e    endpoint
	}{{"ocr", c.ocr}, {"metadata", c.metadata}, {"embedding", c.embedding}, {"rerank", c.rerank}} {
		if item.e.legacy {
			legacy = append(legacy, item.name)
			delete(effective, item.name)
		}
	}
	return map[string]any{"effective": effective, "overrides": input, "legacy_roles": legacy}
}
