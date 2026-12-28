package main

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

const (
	chunkLimit   = 1500
	chunkOverlap = 150
)

type passage struct {
	start, end int
	context    string
}

type chunkMarker struct {
	end, heading    int
	code, container bool
}

var chunkParser = goldmark.New(goldmark.WithExtensions(extension.Table)).Parser()

// Convert CommonMark byte offsets to source lines once. Preserve nested
// markers so large quotes and lists can be split at their child blocks.
func chunkMarkers(body string, lines []string) []chunkMarker {
	offsets := make([]int, len(lines)+1)
	for i, line := range lines {
		offsets[i+1] = offsets[i] + len(line)
	}
	marks := make([]chunkMarker, len(lines))
	root := chunkParser.Parse(text.NewReader([]byte(body)))
	var visit func(ast.Node) int
	visit = func(node ast.Node) int {
		if node.Type() != ast.TypeBlock {
			return 0
		}
		first := sort.SearchInts(offsets, node.Pos()+1) - 1
		last := first + 1
		if spans := node.Lines(); spans.Len() > 0 {
			last = max(last, sort.SearchInts(offsets, spans.At(spans.Len()-1).Stop))
		}
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			last = max(last, visit(child))
		}
		last = min(last, len(lines))
		if first < 0 || first >= last {
			return last
		}
		mark := chunkMarker{end: last}
		switch n := node.(type) {
		case *ast.Heading:
			mark.heading = n.Level
			// Goldmark stores only the text of a Setext heading.
			if last < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[first]), "#") {
				rule := strings.TrimSpace(lines[last])
				if rule != "" && (strings.Trim(rule, "=") == "" || strings.Trim(rule, "-") == "") {
					mark.end++
				}
			}
		case *ast.CodeBlock:
			mark.code = true
		case *ast.FencedCodeBlock:
			mark.code = true
			if last < len(lines) {
				close := strings.TrimSpace(lines[last])
				if strings.HasPrefix(close, "```") || strings.HasPrefix(close, "~~~") {
					mark.end++
				}
			}
		case *ast.Blockquote, *ast.List, *ast.ListItem:
			mark.container = true
		case *ast.Paragraph, *ast.HTMLBlock, *ast.ThematicBreak, *extast.Table:
		default:
			return last
		}
		marks[first] = mark
		return mark.end
	}
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		visit(node)
	}
	return marks
}

type chunkFlow int

const (
	chunkPack chunkFlow = iota
	chunkKeepNext
	chunkTableEnd
)

type chunkBlock struct {
	start, end int
	prefix     string
	flow       chunkFlow
}

func trimChunk(chars []rune, start, end int) (int, int) {
	for start < end && unicode.IsSpace(chars[end-1]) {
		end--
	}
	for start < end && unicode.IsSpace(chars[start]) {
		start++
	}
	return start, end
}

// Embedding-only context prioritizes specific headings and column labels.
// Search offsets always refer to the original, unmodified Markdown.
func chunkPrefix(headings []string, header string) string {
	prefix := ""
	for i := len(headings) - 1; i >= 0; i-- {
		h := headings[i]
		if h == "" {
			continue
		}
		if utf8.RuneCountInString(prefix)+utf8.RuneCountInString(h)+1 > 160 {
			break
		}
		prefix = h + "\n" + prefix
	}
	if header != "" {
		prefix += firstChars(header, 300) + "\n"
	}
	return prefix
}

func appendChunkTable(blocks []chunkBlock, chars []rune, begin, finish int, headings []string, table *chunkTable) []chunkBlock {
	start, end := trimChunk(chars, begin, finish)
	prefix := chunkPrefix(headings, "")
	if end-start <= chunkLimit || len(table.rows) == 0 {
		return append(blocks, chunkBlock{start, end, prefix, chunkPack})
	}
	// The first passage already contains the table header in its source.
	// Later passages carry the same labels as embedding-only context.
	at := begin
	header := chunkPrefix(headings, table.header)
	for _, row := range table.rows {
		before, after := trimChunk(chars, at, begin+row[0])
		if before < after {
			blocks = append(blocks, chunkBlock{before, after, prefix, chunkKeepNext})
		}
		a, b := trimChunk(chars, begin+row[0], begin+row[1])
		blocks = append(blocks, chunkBlock{a, b, header, chunkPack})
		at = begin + row[1]
	}
	tail, end := trimChunk(chars, at, finish)
	if tail < end {
		last := &blocks[len(blocks)-1]
		if last.end-last.start > chunkLimit || end-last.start <= chunkLimit {
			last.end = end
		} else {
			blocks = append(blocks, chunkBlock{tail, end, "", chunkPack})
		}
	}
	blocks[len(blocks)-1].flow = chunkTableEnd
	return blocks
}

func chunkBlocks(titleLen int, body string, chars []rune) []chunkBlock {
	var blocks []chunkBlock
	if titleLen > 0 {
		blocks = append(blocks, chunkBlock{0, titleLen, "", chunkKeepNext})
	}
	lines := strings.SplitAfter(body, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	marks := chunkMarkers(body, lines)
	offsets := make([]int, len(lines)+1)
	offsets[0] = titleLen + 1
	for i, line := range lines {
		offsets[i+1] = offsets[i] + utf8.RuneCountInString(line)
	}
	headings := make([]string, 6)
	type section struct{ level, first int }
	var sections []section
	// Collapse nested sections first so a small child stays intact even
	// when the parent is much larger than the embedding limit.
	closeSections := func(level int) {
		for len(sections) > 0 && sections[len(sections)-1].level >= level {
			first := sections[len(sections)-1].first
			sections = sections[:len(sections)-1]
			end := blocks[len(blocks)-1].end
			if end-blocks[first].start <= chunkLimit {
				blocks = blocks[:first+1]
				blocks[first].end = end
				blocks[first].flow = chunkPack
			}
		}
	}
	for i := 0; i < len(lines); {
		if strings.TrimSpace(lines[i]) == "" {
			i++
			continue
		}
		start := offsets[i]
		mark := marks[i]
		j := max(i+1, mark.end)
		flow := chunkPack
		switch {
		case mark.heading != 0:
			closeSections(mark.heading)
			sections = append(sections, section{mark.heading, len(blocks)})
			clear(headings[mark.heading-1:])
			flow = chunkKeepNext
		case mark.code || mark.container && offsets[j]-start <= chunkLimit:
		default:
			if table := parseChunkTable(lines, i); table != nil {
				blocks = appendChunkTable(blocks, chars, start, offsets[table.end], headings, table)
				i = table.end
				continue
			}
			// OCR frequently omits blank lines around tables. Detect them
			// even when a CommonMark paragraph absorbs the next table.
			j = i + 1
			for j < len(lines) && strings.TrimSpace(lines[j]) != "" && marks[j].end == 0 && parseChunkTable(lines, j) == nil {
				j++
			}
		}
		a, b := trimChunk(chars, start, offsets[j])
		if (mark.code || mark.container) && b-start <= chunkLimit {
			a = start
		}
		blocks = append(blocks, chunkBlock{a, b, chunkPrefix(headings, ""), flow})
		if mark.heading != 0 {
			headings[mark.heading-1] = firstChars(strings.TrimSpace(strings.Trim(strings.TrimSpace(lines[i]), "#")), 120)
		}
		i = j
	}
	closeSections(1)
	return blocks
}

// Only an oversized indivisible block needs overlapping windows. Prefer
// cutting at a line, then a sentence, a word and finally a Unicode character.
func chunkBoundary(chars []rune, start, stop int) int {
	low := start + (stop-start)*2/3
	for level := range 3 {
		for i := stop; i >= low; i-- {
			c := chars[i-1]
			switch level {
			case 0:
				if c == '\n' {
					return i
				}
			case 1:
				if strings.ContainsRune("。！？", c) || strings.ContainsRune(".!?", c) && unicode.IsSpace(chars[i]) {
					return i
				}
			case 2:
				if unicode.IsSpace(c) {
					return i
				}
			}
		}
	}
	return stop
}

func fitChunkPrefix(prefix string, available int) string {
	lines := strings.SplitAfter(prefix, "\n")
	at := len(prefix)
	for i := len(lines) - 1; i >= 0; i-- {
		available -= utf8.RuneCountInString(lines[i])
		if available < 0 {
			break
		}
		at -= len(lines[i])
	}
	return prefix[at:]
}

func passages(title, body string, chars []rune) []passage {
	if len(chars) <= chunkLimit {
		return []passage{{0, len(chars), ""}}
	}
	blocks := chunkBlocks(utf8.RuneCountInString(title), body, chars)
	var out []passage
	for i := 0; i < len(blocks); {
		first := blocks[i]
		start := first.start
		content := i
		for blocks[content].flow == chunkKeepNext && content+1 < len(blocks) && blocks[content+1].start-start <= chunkLimit/3 {
			content++
		}
		if blocks[content].end-blocks[content].start > chunkLimit {
			end := blocks[content].end
			prefix := first.prefix
			for end-start+utf8.RuneCountInString(prefix) > chunkLimit {
				stop := chunkBoundary(chars, start, start+chunkLimit-utf8.RuneCountInString(prefix))
				out = append(out, passage{start, stop, prefix})
				prefix = blocks[content].prefix
				start = stop - chunkOverlap
				for k := start; k < start+chunkOverlap/2; k++ {
					if unicode.IsSpace(chars[k-1]) {
						start = k
						break
					}
				}
			}
			out = append(out, passage{start, end, prefix})
			i = content + 1
			continue
		}
		end := first.end
		if blocks[content].end-start <= chunkLimit {
			end = blocks[content].end
			i = content
		}
		prefix := fitChunkPrefix(first.prefix, chunkLimit-(end-start))
		budget := chunkLimit - utf8.RuneCountInString(prefix)
		i++
		for i < len(blocks) {
			next := blocks[i]
			if blocks[i-1].flow == chunkTableEnd || next.end-start > budget ||
				next.flow == chunkKeepNext && i+1 < len(blocks) && blocks[i+1].end-start > budget {
				break
			}
			end = next.end
			i++
		}
		out = append(out, passage{start, end, prefix})
	}
	return out
}
