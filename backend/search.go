package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type filters struct {
	Collection *int64  `json:"collection"`
	Duplicates bool    `json:"duplicates"`
	IDs        *string `json:"ids"`
	Sort       string  `json:"sort"`
	Offset     int     `json:"offset"`
	Limit      *int    `json:"limit"`
}

func (f filters) byRelevance() bool { return f.Sort == "" || f.Sort == "relevance" }

type searchResults struct {
	Documents      []document `json:"documents"`
	DuplicateTotal int        `json:"duplicate_total"`
	Indexed        int        `json:"indexed"`
	IndexedChunks  int        `json:"indexed_chunks"`
	Total          int        `json:"total"`
	TotalChunks    int        `json:"total_chunks"`
}

func (a *app) list(w http.ResponseWriter, r *http.Request) error {
	var f filters
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return bad("Invalid document filters")
	}
	for k, values := range params {
		if len(values) != 1 {
			return bad("Invalid document filters")
		}
		s := values[0]
		switch k {
		case "collection":
			id, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return bad("Invalid document filters")
			}
			f.Collection = &id
		case "duplicates":
			if s != "true" && s != "false" {
				return bad("Invalid document filters")
			}
			f.Duplicates = s == "true"
		case "ids":
			f.IDs = &s
		case "sort":
			f.Sort = s
		case "offset", "limit":
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 {
				return bad("Invalid document filters")
			}
			if k == "limit" {
				f.Limit = &n
			} else {
				f.Offset = n
			}
		default:
			return bad("Invalid document filters")
		}
	}
	return a.page(w, r.Context(), f, "", false)
}

func (a *app) search(w http.ResponseWriter, r *http.Request) error {
	invalid := bad("Invalid search parameters")
	if r.URL.ForceQuery || r.URL.RawQuery != "" {
		return invalid
	}
	var body jsonFields
	if err := decodeJSON(r, &body, false); err != nil {
		return invalid
	}
	var q string
	var semantic bool
	var f filters
	targets := map[string]any{
		"q": &q, "semantic": &semantic, "collection": &f.Collection, "duplicates": &f.Duplicates,
		"ids": &f.IDs, "sort": &f.Sort, "offset": &f.Offset, "limit": &f.Limit,
	}
	for key, raw := range body {
		if string(raw) == "null" && key != "collection" && key != "ids" && key != "limit" {
			return invalid
		}
		target, ok := targets[key]
		if !ok || json.Unmarshal(raw, target) != nil {
			return invalid
		}
	}
	term := lowerText(strings.TrimSpace(q))
	if term == "" || utf8.RuneCountInString(q) > 256 || utf8.RuneCountInString(term) > 256 {
		return invalid
	}
	return a.page(w, r.Context(), f, term, semantic)
}

// A timer firing and the cancellation becoming visible to a goroutine are
// separate events. Check the clock before accepting work at each cutoff.
func expired(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(deadline)
}

// The same deadline covers device authentication and retrieval.
func searchError(ctx context.Context, err error) error {
	var sq *sqlite.Error
	if expired(ctx) {
		return fail(503, "Search timed out. Please retry.")
	}
	if errors.As(err, &sq) {
		switch sq.Code() & 255 {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_INTERRUPT:
			return fail(503, "Search timed out. Please retry.")
		}
	}
	return err
}

func (a *app) page(w http.ResponseWriter, ctx context.Context, f filters, term string, semantic bool) error {
	limit := 30
	if f.Limit != nil {
		limit = *f.Limit
	}
	if limit < 1 || limit > 100 || f.Offset < 0 || f.Collection != nil && *f.Collection <= 0 || f.IDs != nil && len(*f.IDs) > 8192 {
		return bad("Invalid search parameters")
	}
	switch f.Sort {
	case "", "title", "recent", "oldest", "relevance":
	default:
		return bad("Invalid search parameters")
	}

	c := a.client()
	var v storedVector
	if semantic {
		deadline, _ := ctx.Deadline()
		// A stalled embedding still leaves 300 ms for a keyword result.
		request, cancel := context.WithDeadline(ctx, deadline.Add(-300*time.Millisecond))
		result, err := a.embed(request, c, term, true)
		if err == nil && !expired(request) {
			v = result
		} else if err != nil && request.Err() == nil {
			log.Printf("Embedding unavailable, using keyword results: %v", err)
		}
		cancel()
	}
	rerank := c.rerank.model != "" && v.id != "" && f.byRelevance() && f.Offset < rerankPool
	skip, fetch := 0, limit
	if rerank {
		skip, f.Offset = f.Offset, 0
		fetch = max(rerankPool, skip+limit)
	}
	result, err := a.readPage(ctx, term, f, fetch, v)
	if err != nil {
		return err
	}
	if rerank {
		docs := result.Documents
		if err = a.rerankDocuments(ctx, c, term, docs[:min(rerankPool, len(docs))]); err != nil {
			log.Printf("Reranker unavailable, using fused ranks: %v", err)
		}
		result.Documents = docs[min(skip, len(docs)):min(skip+limit, len(docs))]
	}
	return writeJSON(w, 200, result)
}

func (a *app) readPage(ctx context.Context, term string, f filters, limit int, v storedVector) (searchResults, error) {
	var result searchResults
	read := func() error {
		return transactionContext(ctx, a.reads, func(tx *sql.Tx) error {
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
		return result, searchError(ctx, err)
	case <-ctx.Done():
		return searchResults{}, searchError(ctx, ctx.Err())
	}
}

func (out *searchResults) retrieve(ctx context.Context, tx *sql.Tx, term string, f filters, limit int, v storedVector) error {
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM document_chunks),
        (SELECT count(*) FROM document_chunks WHERE vector IS NOT NULL AND (?1='' OR model=?1)
        AND (ordinal,document_id) NOT IN embedding_replacements),
        (SELECT count(*) FROM duplicate_documents)`, v.id).Scan(&out.TotalChunks, &out.IndexedChunks, &out.DuplicateTotal)
	if err != nil {
		return err
	}
	hits, best, err := candidates(ctx, tx, term, v, f)
	if err != nil {
		return err
	}
	out.Indexed = len(best)
	if v.id == "" || f.Collection != nil {
		err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT document_id) FROM searchable_chunks
            WHERE (?1='' OR model=?1) AND (ordinal,document_id) NOT IN embedding_replacements`, v.id).Scan(&out.Indexed)
		if err != nil {
			return err
		}
	}
	out.Total = len(hits)
	out.Documents = make([]document, 0, min(limit, len(hits)))
	start := min(f.Offset, len(hits))
	for _, h := range hits[start:min(start+limit, len(hits))] {
		doc, _, err := getDocument(ctx, tx, h.id, term, false, v.id, best[h.id])
		if err != nil {
			return err
		}
		out.Documents = append(out.Documents, doc)
	}
	return nil
}
