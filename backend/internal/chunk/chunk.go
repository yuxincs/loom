// Package chunk splits Markdown into bounded passages for embedding.
package chunk

import (
	"errors"
	"iter"
	"strings"
	"unicode/utf8"
)

// Passage spans [Start, End) in Unicode code points of title + "\n" + body.
// Context is prefixed for embedding only. It does not affect the offsets.
type Passage struct {
	Start, End    int
	Text, Context string
}

// Split yields nonblank passages in source order. Materialize text one
// passage at a time so a long document needs only one full rune buffer.
func Split(title, body string) iter.Seq2[Passage, error] {
	return func(yield func(Passage, error) bool) {
		chars := []rune(title + "\n" + body)
		for _, s := range spans(title, body, chars) {
			text := string(chars[s.start:s.end])
			if strings.TrimSpace(text) == "" {
				continue
			}
			if s.end-s.start+utf8.RuneCountInString(s.context) > limit {
				yield(Passage{}, errors.New("Passage exceeds embedding limit"))
				return
			}
			if !yield(Passage{s.start, s.end, text, s.context}, nil) {
				return
			}
		}
	}
}
