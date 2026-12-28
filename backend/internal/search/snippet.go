package search

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/textutil"
)

func snippetAt(excerpt string, anchor int) (string, int) {
	start := max(0, anchor-55)
	return textutil.First(textutil.Skip(excerpt, start), 220), start
}

// PassageSnippet returns the excerpt and its rune offset in the passage.
func PassageSnippet(excerpt, term string) (string, int) {
	lower := textutil.Lower(excerpt)
	pos := -1
	for t := range strings.FieldsSeq(term) {
		if i := strings.Index(lower, t); i >= 0 && (pos < 0 || i < pos) {
			pos = i
		}
	}
	return snippetAt(excerpt, utf8.RuneCountInString(lower[:max(0, pos)]))
}

// KeywordSnippet uses the first FTS hit to locate the excerpt in the body.
func KeywordSnippet(ctx context.Context, tx *sql.Tx, id int64, body, term string) (string, map[string]int, error) {
	const marker = "\x01\x02"
	expr := matchExpression(term)
	var anchor sql.NullInt64
	if expr != "" && !strings.Contains(body, marker) {
		err := tx.QueryRowContext(ctx, `SELECT NULLIF(instr(highlight(documents_fts,1,?3,''),?3),0)-1
             FROM documents_fts WHERE rowid=?1 AND documents_fts MATCH ?2`, id, expr, marker).Scan(&anchor)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", nil, err
		}
	}
	snippet, start := snippetAt(body, int(anchor.Int64))
	if !anchor.Valid {
		return snippet, nil, nil
	}
	return snippet, map[string]int{"start": start, "end": start + utf8.RuneCountInString(snippet)}, nil
}
