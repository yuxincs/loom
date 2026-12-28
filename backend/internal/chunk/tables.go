package chunk

import (
	"iter"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/textutil"
)

// Table positions count Unicode characters from the start of the source
// block. An embedding prefix may repeat labels, never the source passage.
type tableBlock struct {
	end    int // exclusive line index
	header string
	rows   [][2]int
}

func parseTable(lines []string, start int) *tableBlock {
	first := lines[start]
	if opensHTMLTable(first) {
		return parseHTMLTable(lines, start)
	}
	if start+1 >= len(lines) {
		return nil
	}
	divider := lines[start+1]
	if !strings.Contains(divider, "|") || !strings.Contains(divider, "-") {
		return nil
	}
	columns, header := pipeCells(divider), pipeCells(first)
	if len(columns) == 0 || len(columns) != len(header) {
		return nil
	}
	for _, col := range columns {
		s := strings.TrimSuffix(strings.TrimPrefix(col, ":"), ":")
		if s == "" || strings.Trim(s, "-") != "" {
			return nil
		}
	}
	for i, h := range header {
		header[i] = strings.ReplaceAll(strings.Trim(h, "*`"), `\|`, "|")
	}
	t := &tableBlock{end: start + 2, header: strings.Join(header, " | ")}
	offset := utf8.RuneCountInString(first) + utf8.RuneCountInString(divider)
	for _, line := range lines[start+2:] {
		text := strings.TrimLeftFunc(line, unicode.IsSpace)
		hashes := strings.TrimLeft(text, "#")
		r, _ := utf8.DecodeRuneInString(hashes)
		if len(hashes) != len(text) && unicode.IsSpace(r) || strings.HasPrefix(text, ">") ||
			strings.HasPrefix(text, "- ") || strings.HasPrefix(text, "+ ") || strings.HasPrefix(text, "* ") ||
			strings.HasPrefix(text, "~~~") || strings.HasPrefix(text, "```") || len(pipeCells(line)) == 0 {
			break
		}
		end := offset + utf8.RuneCountInString(line)
		t.rows = append(t.rows, [2]int{offset, end})
		offset = end
		t.end++
	}
	return t
}

// Leading and trailing pipes are optional. Escaped pipes stay in their cells.
func pipeCells(line string) []string {
	start := 0
	escaped := false
	var cells []string
	for i, c := range line {
		if c == '|' && !escaped {
			cells = append(cells, strings.TrimSpace(line[start:i]))
			start = i + 1
		}
		escaped = c == '\\' && !escaped
	}
	if len(cells) == 0 {
		return nil
	}
	if last := strings.TrimSpace(line[start:]); last != "" {
		cells = append(cells, last)
	}
	if cells[0] == "" {
		cells = cells[1:]
	}
	return cells
}

func opensHTMLTable(line string) bool {
	tag := strings.TrimLeftFunc(line, unicode.IsSpace)
	if i := strings.IndexAny(tag, "> \t\n\r"); i >= 0 {
		tag = tag[:i]
	}
	return strings.EqualFold(tag, "<table")
}

// Consume only a complete block. A malformed OCR table must not swallow
// the rest of the document, even when another table follows immediately.
func parseHTMLTable(lines []string, start int) *tableBlock {
	t := new(tableBlock)
	for i := start; i < len(lines); i++ {
		if i > start && opensHTMLTable(lines[i]) {
			break
		}
		tail, ok := strings.CutSuffix(strings.TrimRightFunc(lines[i], unicode.IsSpace), ">")
		if j := strings.LastIndexByte(tail, '<'); ok && j >= 0 && strings.EqualFold(strings.TrimRightFunc(tail[j+1:], unicode.IsSpace), "/table") {
			t.end = i + 1
			break
		}
	}
	if t.end == 0 {
		return nil
	}
	src := strings.Join(lines[start:t.end], "")
	var heads []string
	inHead := false
	row, at, offset := -1, 0, 0
	var inferred string
	for tag := range tags(src) {
		switch tag.name {
		case "thead":
			inHead = true
		case "/thead":
			inHead = false
		case "tr":
			row = tag.start
		case "/tr":
			if row < 0 {
				continue
			}
			begin := row
			row = -1
			if len(t.rows) == 0 {
				labels, explicit := tableLabels(src[begin:tag.end])
				text := strings.Join(labels, " | ")
				if inHead || explicit {
					if text != "" {
						heads = append(heads, text)
					}
					continue
				}
				// Some OCR outputs use td even for column names. Keep this
				// candidate in the source and repeat it only if plausible.
				if len(heads) == 0 && utf8.RuneCountInString(text) <= 256 && strings.IndexFunc(text, unicode.IsNumber) < 0 {
					alphabetic := 0
					for _, label := range labels {
						if utf8.RuneCountInString(label) > 64 {
							alphabetic = 0
							break
						}
						if strings.IndexFunc(label, textutil.IsAlphabetic) >= 0 {
							alphabetic++
						}
					}
					if alphabetic >= 2 {
						inferred = text
					}
				}
			}
			from := offset + utf8.RuneCountInString(src[at:begin])
			offset = from + utf8.RuneCountInString(src[begin:tag.end])
			at = tag.end
			t.rows = append(t.rows, [2]int{from, offset})
		}
	}
	if len(t.rows) > 1 && inferred != "" {
		heads = append(heads, inferred)
	}
	t.header = strings.Join(heads, "\n")
	return t
}

type tag struct {
	start, end int
	name       string
}

// Retain byte spans even for multiple rows per line and quoted attributes.
func tags(src string) iter.Seq[tag] {
	return func(yield func(tag) bool) {
		for pos := 0; pos < len(src); {
			idx := strings.IndexByte(src[pos:], '<')
			if idx < 0 {
				return
			}
			start := pos + idx
			var quote byte
			end := start + 1
			for ; end < len(src); end++ {
				c := src[end]
				if quote != 0 {
					if c == quote {
						quote = 0
					}
				} else if c == '\'' || c == '"' {
					quote = c
				} else if c == '<' {
					start = end
				} else if c == '>' {
					break
				}
			}
			if end == len(src) {
				return
			}
			name := strings.TrimLeft(src[start+1:end], " \t\r\n\f\v")
			if i := strings.IndexAny(name, " \t\r\n\f\v"); i >= 0 {
				name = name[:i]
			}
			pos = end + 1
			if !yield(tag{start, pos, strings.ToLower(name)}) {
				return
			}
		}
	}
}

func tableLabels(row string) ([]string, bool) {
	var labels []string
	var cell strings.Builder
	allTH := true
	start := -1
	for tag := range tags(row) {
		if start >= 0 {
			cell.WriteString(row[start:tag.start])
			cell.WriteByte(' ')
			start = tag.end
		}
		switch tag.name {
		case "th", "td":
			start = tag.end
			allTH = allTH && tag.name == "th"
		case "/th", "/td":
			label := strings.ReplaceAll(strings.ReplaceAll(cell.String(), "&nbsp;", " "), "&amp;", "&")
			label = strings.Join(strings.Fields(label), " ")
			if label != "" {
				labels = append(labels, label)
			}
			cell.Reset()
			start = -1
		}
	}
	return labels, allTH && len(labels) > 0
}
