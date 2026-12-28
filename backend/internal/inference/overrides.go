package inference

import (
	"bytes"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// Overrides is the model selection stored in SQLite. Requests cannot set
// provider addresses or API keys.
type Overrides struct {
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

// ParseOverrides round-trips the input to reject nulls, noncanonical field
// names and missing required fields.
func ParseOverrides(raw []byte) (Overrides, error) {
	var input Overrides
	invalid := errors.New("Invalid model settings")
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !utf8.Valid(raw) || d.Decode(&input) != nil {
		return input, invalid
	}
	if spec := input.Rerank; spec != nil && spec.Score != nil && *spec.Score != "logit" && *spec.Score != "probability" {
		return input, invalid
	}
	if spec := input.Embedding; spec != nil && spec.Dimensions != nil && *spec.Dimensions < 0 {
		return input, invalid
	}
	var original, normalized map[string]any
	canonical, _ := json.Marshal(input)
	if json.Unmarshal(raw, &original) != nil || json.Unmarshal(canonical, &normalized) != nil {
		return input, invalid
	}
	left, _ := json.Marshal(original)
	right, _ := json.Marshal(normalized)
	if !bytes.Equal(left, right) {
		return input, invalid
	}
	return input, nil
}

// Settings returns the user-visible selection without provider credentials.
func (c *Client) Settings(input Overrides) map[string]any {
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
