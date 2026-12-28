package search

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuxincs/loom/backend/internal/textutil"
	"github.com/yuxincs/loom/backend/internal/vector"
)

// RerankPool bounds the number of results sent to the reranker.
const RerankPool = 50

func matchExpression(q string) string {
	terms := strings.FieldsFunc(q, func(r rune) bool { return !textutil.IsAlphanumeric(r) })
	if strings.IndexFunc(q, unicode.IsNumber) >= 0 && strings.IndexFunc(q, func(r rune) bool { return !textutil.IsAlphanumeric(r) && !strings.ContainsRune("-_/.", r) }) < 0 {
		return `"` + strings.Join(terms, " ") + `"`
	}
	seen := map[string]bool{}
	var quoted []string
	for _, s := range terms {
		key := textutil.Lower(s)
		if !seen[key] {
			quoted = append(quoted, `"`+s+`"`)
			seen[key] = true
		}
	}
	return strings.Join(quoted, " OR ")
}

type passageHit struct {
	score   float64
	ordinal int
}

func vectorHits(ctx context.Context, tx *sql.Tx, v vector.Value, collection *int64) (map[int64]*passageHit, error) {
	best := map[int64]*passageHit{}
	if v.ID == "" {
		return best, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT document_id,ordinal,vector FROM searchable_chunks
        WHERE model=?1 AND length(vector)=?2 AND (?3 IS NULL OR document_id IN
        (SELECT document_id FROM collection_members WHERE collection_id=?3 AND source<>'excluded'))`, v.ID, len(v.Data), collection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var ordinal int
		var data sql.RawBytes
		if err = rows.Scan(&id, &ordinal, &data); err != nil {
			return nil, err
		}
		score, valid := vector.Cosine(data, v.Data)
		if !valid {
			continue
		}
		current := best[id]
		if current == nil || score > current.score || score == current.score && ordinal < current.ordinal {
			best[id] = &passageHit{score, ordinal}
		}
	}
	return best, rows.Err()
}

func bm25(ctx context.Context, tx *sql.Tx, term string) (map[int64]float64, error) {
	expr := matchExpression(term)
	out := map[int64]float64{}
	if expr == "" {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT rowid,-bm25(documents_fts,8,1,5,5) FROM documents_fts WHERE documents_fts MATCH ?", expr)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var score float64
		if err = rows.Scan(&id, &score); err != nil {
			return nil, err
		}
		out[id] = score
	}
	return out, rows.Err()
}

type scoreRange struct {
	lo, hi float64
	valid  bool
}

func (r *scoreRange) add(v float64) {
	if !r.valid {
		r.lo, r.hi, r.valid = v, v, true
	}
	r.lo = min(r.lo, v)
	r.hi = max(r.hi, v)
}
func (r scoreRange) normalize(v float64) float64 {
	if r.lo == r.hi {
		return 1
	}
	return (v - r.lo) / (r.hi - r.lo)
}

type candidate struct {
	id          int64
	title, date string
	score       float64
}

func rank(ctx context.Context, tx *sql.Tx, term string, v vector.Value, f Filters) ([]candidate, map[int64]*passageHit, error) {
	lexical, err := bm25(ctx, tx, term)
	if err != nil {
		return nil, nil, err
	}
	best, err := vectorHits(ctx, tx, v, f.Collection)
	if err != nil {
		return nil, nil, err
	}
	var ids map[int64]bool
	if f.IDs != nil {
		ids = map[int64]bool{}
		for s := range strings.SplitSeq(*f.IDs, ",") {
			if id, e := strconv.ParseInt(s, 10, 64); e == nil {
				ids[id] = true
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,title,date FROM documents
        WHERE (?1 IS NULL OR id IN (SELECT document_id FROM collection_members
        WHERE collection_id=?1 AND source<>'excluded'))
        AND (NOT ?2 OR id IN (SELECT document_id FROM duplicate_documents))`, f.Collection, f.Duplicates)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var hits []candidate
	var sparse, dense scoreRange
	for rows.Next() {
		var h candidate
		if err = rows.Scan(&h.id, &h.title, &h.date); err != nil {
			return nil, nil, err
		}
		if ids != nil && !ids[h.id] {
			continue
		}
		h.title = textutil.Lower(h.title)
		bm, keyword := lexical[h.id]
		semantic := best[h.id]
		if term != "" && h.title != term && !keyword && semantic == nil {
			continue
		}
		if keyword {
			sparse.add(bm)
		}
		if semantic != nil {
			dense.add(semantic.score)
		}
		hits = append(hits, h)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	relevance := term != "" && f.ByRelevance()
	if relevance {
		for i, h := range hits {
			if score, ok := lexical[h.id]; ok {
				hits[i].score = sparse.normalize(score)
			}
			if semantic := best[h.id]; semantic != nil {
				hits[i].score += 2 * dense.normalize(semantic.score)
			}
		}
	}
	slices.SortFunc(hits, func(a, b candidate) int {
		switch {
		case relevance:
			if exact := exactOrder(a.title, b.title, term); exact != 0 {
				return exact
			}
			return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.id, b.id))
		case f.Sort == "title":
			return cmp.Or(strings.Compare(a.title, b.title), cmp.Compare(b.id, a.id))
		case f.Sort == "oldest":
			return cmp.Or(strings.Compare(a.date, b.date), cmp.Compare(b.id, a.id))
		default:
			return cmp.Or(strings.Compare(b.date, a.date), cmp.Compare(b.id, a.id))
		}
	})
	return hits, best, ctx.Err()
}

func exactOrder(left, right, term string) int {
	if left == term && right != term {
		return -1
	}
	if left != term && right == term {
		return 1
	}
	return 0
}

// RerankInput prepares one model input using the displayed passage.
func RerankInput(title, snippet string) string {
	return textutil.First(title+"\n"+snippet, 1500)
}

// Rerank applies one score per document in place. Exact title matches stay
// first, and equal scores retain the original retrieval order.
func Rerank[T any](docs []T, term string, scores []float64, title func(T) string) {
	type ranked struct {
		doc   T
		title string
		score float64
	}
	sorted := make([]ranked, len(docs))
	for i, d := range docs {
		sorted[i] = ranked{d, textutil.Lower(title(d)), scores[i]}
	}
	slices.SortStableFunc(sorted, func(l, r ranked) int {
		return cmp.Or(exactOrder(l.title, r.title, term), cmp.Compare(r.score, l.score))
	})
	for i, row := range sorted {
		docs[i] = row.doc
	}
}
