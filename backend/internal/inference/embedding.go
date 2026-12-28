package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
	"github.com/yuxincs/loom/backend/internal/vector"
)

func (c *Client) LegacyEmbedding() bool  { return c.embedding.legacy }
func (c *Client) EmbeddingModel() string { return c.embedding.model }

// ConfiguredModel returns a copy of the configured embedding space, or nil
// if the provider needs to identify it at runtime.
func (c *Client) ConfiguredModel() *vector.Model {
	if c.embedding.legacy {
		return nil
	}
	model := c.space.Model
	return &model
}

// Discover resolves the configured or legacy provider's embedding space.
func (c *Client) Discover(ctx context.Context) (*vector.Model, error) {
	if model := c.ConfiguredModel(); model != nil {
		return model, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var response jsonutil.Fields
	if err := c.embedding.request(ctx, "embeddings/model", nil, &response); err != nil {
		return nil, err
	}
	var m vector.Model
	if !response.Read("model_id", &m.ID) || !response.Read("dimensions", &m.Dimensions) ||
		strings.TrimSpace(m.ID) == "" || m.Dimensions < 1 || m.Dimensions > math.MaxInt/4 {
		return nil, errors.New("Invalid embedding model identity")
	}
	return &m, nil
}

type coordinates []float32

func (v *coordinates) UnmarshalJSON(raw []byte) error {
	// encoding/json accepts null as a float32 zero. A numeric array cannot
	// contain this token anywhere, even when its width and norm look valid.
	if bytes.Contains(raw, []byte("null")) {
		return errProviderJSON
	}
	return json.Unmarshal(raw, (*[]float32)(v))
}

// Embed returns a normalized vector using the provider's query or passage prefix.
func (c *Client) Embed(ctx context.Context, text string, query bool) (vector.Value, error) {
	var id string
	var values coordinates
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 1500 {
		return vector.Value{}, errors.New("Invalid embedding input")
	}
	if !query {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
	}
	var response jsonutil.Fields
	if c.embedding.legacy {
		if err := c.embedding.request(ctx, "embeddings", map[string]any{"content": text, "query": query}, &response); err != nil {
			return vector.Value{}, err
		}
		if !response.Read("model_id", &id) || !response.Read("embedding", &values) {
			return vector.Value{}, errProviderJSON
		}
	} else {
		prefix := c.space.passage
		if query {
			prefix = c.space.query
		}
		body := map[string]string{"model": c.embedding.model, "input": prefix + text, "encoding_format": "float"}
		if err := c.embedding.request(ctx, "embeddings", body, &response); err != nil {
			return vector.Value{}, err
		}
		var model *string
		if raw := response["model"]; raw != nil && (json.Unmarshal(raw, &model) != nil || model != nil && *model != c.embedding.model) {
			return vector.Value{}, errors.New("Embedding provider returned a different model")
		}
		var data []jsonutil.Fields
		var index int
		if !response.Read("data", &data) || len(data) != 1 ||
			!data[0].Read("index", &index) || index != 0 ||
			!data[0].Read("embedding", &values) || len(values) != c.space.Dimensions {
			return vector.Value{}, errors.New("Unexpected embedding dimension or index")
		}
		id = c.space.ID
	}
	var norm float64
	for _, v := range values {
		norm += float64(v) * float64(v)
	}
	norm = math.Sqrt(norm)
	if strings.TrimSpace(id) == "" || norm == 0 || math.IsInf(norm, 0) || math.IsNaN(norm) {
		return vector.Value{}, errors.New("Invalid embedding")
	}
	for i, v := range values {
		values[i] = float32(float64(v) / norm)
	}
	return vector.Pack(id, values), nil
}
