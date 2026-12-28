// Package search retrieves and ranks documents and selects matching excerpts.
package search

import (
	"context"
	"database/sql"

	"github.com/yuxincs/loom/backend/internal/vector"
)

// Filters are shared by document listings and search.
type Filters struct {
	Collection *int64  `json:"collection"`
	Duplicates bool    `json:"duplicates"`
	IDs        *string `json:"ids"`
	Sort       string  `json:"sort"`
	Offset     int     `json:"offset"`
	Limit      *int    `json:"limit"`
}

func (f Filters) ByRelevance() bool { return f.Sort == "" || f.Sort == "relevance" }

// Counts describes the candidate set and the library's indexing progress.
type Counts struct {
	DuplicateTotal int `json:"duplicate_total"`
	Indexed        int `json:"indexed"`
	IndexedChunks  int `json:"indexed_chunks"`
	Total          int `json:"total"`
	TotalChunks    int `json:"total_chunks"`
}

// Hit identifies the best matching passage, if one exists.
type Hit struct {
	ID      int64
	Ordinal *int
}

type Page struct {
	Counts
	Hits []Hit
}

// Candidates returns one page of ranked document IDs and counts. The caller
// loads only those documents, in the same read transaction.
func Candidates(ctx context.Context, tx *sql.Tx, term string, f Filters, limit int, v vector.Value) (Page, error) {
	var out Page
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM document_chunks),
        (SELECT count(*) FROM document_chunks WHERE vector IS NOT NULL AND (?1='' OR model=?1)
        AND (ordinal,document_id) NOT IN embedding_replacements),
        (SELECT count(*) FROM duplicate_documents)`, v.ID).Scan(&out.TotalChunks, &out.IndexedChunks, &out.DuplicateTotal)
	if err != nil {
		return Page{}, err
	}
	hits, best, err := rank(ctx, tx, term, v, f)
	if err != nil {
		return Page{}, err
	}
	out.Indexed = len(best)
	if v.ID == "" || f.Collection != nil {
		err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT document_id) FROM searchable_chunks
            WHERE (?1='' OR model=?1) AND (ordinal,document_id) NOT IN embedding_replacements`, v.ID).Scan(&out.Indexed)
		if err != nil {
			return Page{}, err
		}
	}
	out.Total = len(hits)
	start := min(f.Offset, len(hits))
	window := hits[start:min(start+limit, len(hits))]
	out.Hits = make([]Hit, len(window))
	for i, h := range window {
		out.Hits[i].ID = h.id
		if passage := best[h.id]; passage != nil {
			out.Hits[i].Ordinal = &passage.ordinal
		}
	}
	return out, nil
}
