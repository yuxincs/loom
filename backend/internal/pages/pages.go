// Package pages maps OCR text and scan corrections to physical document pages.
package pages

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Range identifies one page by its offsets in the Markdown, counted in Unicode
// scalar values without a title prefix.
type Range struct {
	Page  int `json:"page"`
	Start int `json:"start"`
	End   int `json:"end"`
}

// A blank sheet legitimately has equal offsets, often both zero. Missing
// or null fields must not silently become a blank sheet.
func (r *Range) UnmarshalJSON(data []byte) error {
	var v struct{ Page, Start, End *int }
	if err := json.Unmarshal(data, &v); err != nil || v.Page == nil || v.Start == nil || v.End == nil {
		return errors.New("invalid OCR page range")
	}
	*r = Range{*v.Page, *v.Start, *v.End}
	return nil
}

// Ranges covers every physical page, including blank sheets. A nil slice means
// an older provider supplied no mapping.
type Ranges []Range

func (r *Ranges) UnmarshalJSON(data []byte) error {
	var ranges []Range
	if err := json.Unmarshal(data, &ranges); err != nil || ranges == nil {
		return errors.New("invalid OCR page ranges")
	}
	*r = ranges
	return nil
}

// Validate checks the order, count and text coverage of a supplied mapping.
func (r Ranges) Validate(text string, count int) error {
	if r == nil {
		return nil
	}
	if count < 1 || len(r) != count || strings.TrimSpace(text) != text {
		return errors.New("invalid OCR page mapping")
	}
	// Consume UTF-8 once so out-of-range offsets never become slice bounds.
	offset := 0
	for i, span := range r {
		if span.Page != i+1 || span.Start < offset || span.End < span.Start {
			return errors.New("invalid OCR page order")
		}
		for offset < span.End {
			ch, size := utf8.DecodeRuneInString(text)
			if size == 0 || (offset < span.Start && !unicode.IsSpace(ch)) {
				return errors.New("invalid OCR text coverage")
			}
			text = text[size:]
			offset++
		}
	}
	if text != "" {
		return errors.New("incomplete OCR page coverage")
	}
	return nil
}

// RestoreRanges decodes a stored mapping and checks it against the transcript.
func RestoreRanges(raw *string, text string, count int) (Ranges, error) {
	if raw == nil {
		return nil, nil
	}
	var ranges Ranges
	if err := json.Unmarshal([]byte(*raw), &ranges); err != nil {
		return nil, err
	}
	return ranges, ranges.Validate(text, count)
}

func appendPageText(markdown *string, text, separator string) int {
	if *markdown == "" || text == "" {
		separator = ""
	}
	*markdown += separator + text
	return utf8.RuneCountInString(separator)
}

// Push appends a page and records its range in the resulting Markdown.
func (r *Ranges) Push(markdown *string, text, separator string) {
	text = strings.TrimSpace(text)
	start := appendPageText(markdown, text, separator)
	if n := len(*r); n > 0 {
		start += (*r)[n-1].End
	}
	*r = append(*r, Range{len(*r) + 1, start, start + utf8.RuneCountInString(text)})
}

// AppendPages joins transcripts, preserving the mapping only if both inputs have one.
func (r *Ranges) AppendPages(markdown *string, pageOffset int, text string, next Ranges) {
	gap := appendPageText(markdown, text, "\n\n")
	if pageOffset == 0 {
		*r = next
		return
	}
	if len(*r) == 0 || len(next) == 0 {
		// A partial mapping would silently attribute text to the wrong pages.
		*r = nil
		return
	}
	offset := (*r)[len(*r)-1].End + gap
	for _, p := range next {
		*r = append(*r, Range{p.Page + pageOffset, p.Start + offset, p.End + offset})
	}
}

// Select reorders a transcript according to one-based page numbers.
// Adjacent pages may share a Markdown table, so keep their original
// separators. Older transcripts sometimes omit markers at batch joins.
// Without reliable boundaries the caller may only keep the whole document.
func Select(raw *string, text string, count int, order []int) (string, Ranges, error) {
	type part struct{ gap, body string }
	var parts []part
	switch {
	case raw != nil && strings.TrimSpace(*raw) != "[]":
		ranges, err := RestoreRanges(raw, text, count)
		if err != nil || order == nil {
			return text, ranges, err
		}
		// Convert from verified scalar offsets to slices of the original bytes.
		take := func(n int) string {
			start := text
			for range n {
				_, size := utf8.DecodeRuneInString(text)
				text = text[size:]
			}
			return start[:len(start)-len(text)]
		}
		prev := 0
		for _, p := range ranges {
			parts = append(parts, part{take(p.Start - prev), take(p.End - p.Start)})
			prev = p.End
		}
	case count == 1:
		parts = append(parts, part{"", text})
	default:
		start, offset := 0, 0
		for line := range strings.SplitAfterSeq(text, "\n") {
			if strings.TrimRight(line, " \t\r\n") == "<!-- page-break -->" {
				parts = append(parts, part{"\n\n", text[start:offset]})
				start = offset + len(line)
			}
			offset += len(line)
		}
		parts = append(parts, part{"\n\n", text[start:]})
		if len(parts) != count {
			return text, nil, nil
		}
	}
	var out string
	var spans Ranges
	previous := 0
	n := len(parts)
	if order != nil {
		n = len(order)
	}
	for i := range n {
		page := i + 1
		if order != nil {
			page = order[i]
		}
		if page < 1 || page > len(parts) {
			return "", nil, errors.New("invalid OCR page selection")
		}
		p := parts[page-1]
		if previous+1 != page || p.gap == "" {
			p.gap = "\n\n"
		}
		spans.Push(&out, p.body, p.gap)
		previous = page
	}
	return out, spans, nil
}

// Correction records the quarter-turn and fine rotation for a scanned page.
type Correction struct {
	Page       int     `json:"page"`
	Clockwise  int     `json:"clockwise"`
	Confidence float64 `json:"confidence"`
	Deskew     float64 `json:"deskew"`
}

// Corrections contains only corrected pages in increasing page order.
type Corrections []Correction

func (r *Corrections) UnmarshalJSON(data []byte) error {
	var rows []struct {
		Page, Clockwise    *int
		Confidence, Deskew *float64
	}
	if err := json.Unmarshal(data, &rows); err != nil || rows == nil {
		return errors.New("invalid OCR page corrections")
	}
	out := make(Corrections, len(rows))
	for i, v := range rows {
		if v.Page == nil || v.Clockwise == nil || v.Confidence == nil || v.Deskew == nil {
			return errors.New("incomplete OCR page correction")
		}
		out[i] = Correction{*v.Page, *v.Clockwise, *v.Confidence, *v.Deskew}
	}
	*r = out
	return nil
}

// Validate checks page order, orientation confidence and correction limits.
func (r Corrections) Validate(pages int) error {
	previous := 0
	for _, c := range r {
		if c.Page <= previous || c.Page > pages || c.Clockwise < 0 || c.Clockwise > 270 || c.Clockwise%90 != 0 ||
			!(c.Confidence >= 0 && c.Confidence <= 1) || c.Clockwise != 0 && c.Confidence < 0.9 ||
			!(c.Deskew >= -5 && c.Deskew <= 5) || c.Clockwise == 0 && c.Deskew == 0 {
			return errors.New("invalid OCR page correction")
		}
		previous = c.Page
	}
	return nil
}

// RestoreCorrections decodes and validates the stored page transformations.
func RestoreCorrections(raw *string, pages int) (Corrections, error) {
	if raw == nil {
		return nil, nil
	}
	var r Corrections
	if err := json.Unmarshal([]byte(*raw), &r); err != nil || r == nil {
		return nil, errors.New("invalid OCR page corrections")
	}
	return r, r.Validate(pages)
}

// At returns the clockwise rotation and deskew for a page, or zeroes if unchanged.
func (r Corrections) At(page int) (int, float64) {
	for _, c := range r {
		if c.Page == page {
			return c.Clockwise, c.Deskew
		}
		if c.Page > page {
			break
		}
	}
	return 0, 0
}

// AppendPages remaps corrections in the specified page order after the offset.
func (r *Corrections) AppendPages(source Corrections, offset int, order []int) {
	if order == nil {
		for _, c := range source {
			c.Page += offset
			*r = append(*r, c)
		}
		return
	}
	byPage := make(map[int]Correction, len(source))
	for _, c := range source {
		byPage[c.Page] = c
	}
	for i, page := range order {
		if c, ok := byPage[page]; ok {
			c.Page = offset + i + 1
			*r = append(*r, c)
		}
	}
}
