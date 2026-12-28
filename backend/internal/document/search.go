package document

import (
	"context"
	"database/sql"
	"log"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/search"
	"github.com/yuxincs/loom/backend/internal/vector"
)

// Results reports the selected documents and totals from one consistent read.
type Results struct {
	Documents []Document `json:"documents"`
	search.Counts
}

// A timer firing and the cancellation becoming visible to a goroutine are
// separate events. Check the clock before accepting work at each cutoff.
func expired(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(deadline)
}

// SearchError maps deadline and SQLite interruptions consistently during
// device authentication and retrieval.
func SearchError(ctx context.Context, err error) error {
	if expired(ctx) || db.BusyOrInterrupted(err) {
		return problem.New(problem.Unavailable, "Search timed out. Please retry.")
	}
	return err
}

// Page lists or searches documents, falling back to lexical retrieval or fused
// ranks if a model is unavailable within the caller's deadline.
func (s *Service) Page(ctx context.Context, f search.Filters, term string, semantic bool) (Results, error) {
	limit := 30
	if f.Limit != nil {
		limit = *f.Limit
	}
	if limit < 1 || limit > 100 || f.Offset < 0 || f.Collection != nil && *f.Collection <= 0 || f.IDs != nil && len(*f.IDs) > 8192 {
		return Results{}, problem.New(problem.Invalid, "Invalid search parameters")
	}
	switch f.Sort {
	case "", "title", "recent", "oldest", "relevance":
	default:
		return Results{}, problem.New(problem.Invalid, "Invalid search parameters")
	}

	c := s.deps.Models.Client()
	var v vector.Value
	if semantic {
		deadline, _ := ctx.Deadline()
		// A stalled embedding still leaves 300 ms for a keyword result.
		request, cancel := context.WithDeadline(ctx, deadline.Add(-300*time.Millisecond))
		result, err := s.queryEmbedding(request, c, term)
		if err == nil && !expired(request) {
			v = result
		} else if err != nil && request.Err() == nil {
			log.Printf("Embedding unavailable, using keyword results: %v", err)
		}
		cancel()
	}
	rerank := c.RerankEnabled() && v.ID != "" && f.ByRelevance() && f.Offset < search.RerankPool
	skip, fetch := 0, limit
	if rerank {
		skip, f.Offset = f.Offset, 0
		fetch = max(search.RerankPool, skip+limit)
	}
	result, err := s.readPage(ctx, term, f, fetch, v)
	if err != nil {
		return Results{}, err
	}
	if rerank {
		docs := result.Documents
		if err = s.rerankDocuments(ctx, c, term, docs[:min(search.RerankPool, len(docs))]); err != nil {
			log.Printf("Reranker unavailable, using fused ranks: %v", err)
		}
		result.Documents = docs[min(skip, len(docs)):min(skip+limit, len(docs))]
	}
	return result, nil
}

func (s *Service) queryEmbedding(ctx context.Context, c *inference.Client, term string) (vector.Value, error) {
	start := time.Now()
	v, err := c.Embed(ctx, term, true)
	if err != nil {
		return vector.Value{}, err
	}
	// A legacy provider can change vector spaces without a settings update.
	if c.LegacyEmbedding() {
		_, model, _ := s.deps.Models.IndexingState()
		if model == nil || !model.Matches(v) {
			s.deps.Models.SetLegacyIndex(nil)
			s.deps.WakeIndex()
		}
	}
	s.deps.Metrics.Latency("embedding", start, true)
	return v, nil
}

func (s *Service) readPage(ctx context.Context, term string, f search.Filters, limit int, v vector.Value) (Results, error) {
	var result Results
	read := func() error {
		return db.TransactionContext(ctx, s.deps.Reads, func(tx *sql.Tx) error {
			return result.retrieve(ctx, tx, term, f, limit, v)
		})
	}
	if term == "" {
		err := read()
		return result, err
	}
	// SQLite observes ctx. Sorting and filesystem operations such as Stat
	// cannot be interrupted mid-call, so stop waiting for those at expiry.
	done := make(chan error, 1)
	go func() { done <- read() }()
	select {
	case err := <-done:
		return result, SearchError(ctx, err)
	case <-ctx.Done():
		return Results{}, SearchError(ctx, ctx.Err())
	}
}

func (out *Results) retrieve(ctx context.Context, tx *sql.Tx, term string, f search.Filters, limit int, v vector.Value) error {
	page, err := search.Candidates(ctx, tx, term, f, limit, v)
	if err != nil {
		return err
	}
	out.Counts = page.Counts
	out.Documents = make([]Document, 0, len(page.Hits))
	for _, hit := range page.Hits {
		doc, _, err := getDocument(ctx, tx, hit.ID, term, false, v.ID, hit.Ordinal)
		if err != nil {
			return err
		}
		out.Documents = append(out.Documents, doc)
	}
	return nil
}

func (s *Service) rerankDocuments(ctx context.Context, c *inference.Client, term string, docs []Document) error {
	if len(docs) < 2 || expired(ctx) {
		return nil
	}
	inputs := make([]string, len(docs))
	for i, d := range docs {
		inputs[i] = search.RerankInput(d["title"].(string), d["snippet"].(string))
	}
	start := time.Now()
	scores, err := c.Scores(ctx, term, inputs)
	if err != nil {
		return err
	}
	if expired(ctx) {
		return &inference.Error{Kind: "timeout"}
	}
	s.deps.Metrics.Latency("rerank", start, true)
	search.Rerank(docs, term, scores, func(d Document) string { return d["title"].(string) })
	return nil
}
