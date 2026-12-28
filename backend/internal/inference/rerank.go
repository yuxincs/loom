package inference

import (
	"context"
	"errors"
	"math"
	"slices"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
)

func (c *Client) RerankEnabled() bool { return c.rerank.model != "" }

// Scores returns logits in the same order as the input passages. Providers
// rejecting large requests fall back to batches of ten.
func (c *Client) Scores(ctx context.Context, query string, docs []string) ([]float64, error) {
	if !c.RerankEnabled() {
		return nil, errors.New("Reranking is disabled")
	}
	const small = 10
	if len(docs) <= small {
		return c.rankBatch(ctx, query, docs)
	}
	if !c.rerank.legacy && !c.smallBatches.Load() {
		result, err := c.rankBatch(ctx, query, docs)
		var p *Error
		if !errors.As(err, &p) || (p.Status != 400 && p.Status != 413 && p.Status != 422) {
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

func (c *Client) rankBatch(ctx context.Context, query string, docs []string) ([]float64, error) {
	body := map[string]any{"query": query, "documents": docs}
	if !c.rerank.legacy {
		body["model"] = c.rerank.model
	}
	var response jsonutil.Fields
	if err := c.rerank.request(ctx, "rerank", body, &response); err != nil {
		return nil, err
	}
	var results []jsonutil.Fields
	if !response.Read("results", &results) || len(results) != len(docs) {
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
		if !hit.Read(scoreKey, &v) {
			return nil, errors.New("Missing relevance score")
		}
		if !hit.Read("index", &i) || i < 0 || i >= len(docs) {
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
