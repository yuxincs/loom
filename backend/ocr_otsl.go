package main

import (
	"fmt"
	"regexp"
	"strings"
)

var cellMarker = regexp.MustCompile("<[felux]cel>")
var escapeCell = strings.NewReplacer("\r", " ", "\n", " ", "&", "&amp;", "<", "&lt;", ">", "&gt;")

func cellValue(cell string) (string, bool) {
	if cell == "<ecel>" {
		return "", true
	}
	text, ok := strings.CutPrefix(cell, "<fcel>")
	return escapeCell.Replace(strings.TrimSpace(text)), ok
}

// MiniCPM emits one token per grid position. Simple grids become Markdown,
// while spans require HTML. An invalid grid requests a plain-text retry.
func otslTable(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "<otsl>") || !strings.HasSuffix(raw, "</otsl>") {
		return "", false
	}
	body := strings.TrimSpace(raw[len("<otsl>") : len(raw)-len("</otsl>")])
	var rows [][]string
	width, spans := 0, false
	for line := range strings.SplitSeq(strings.TrimSuffix(body, "<nl>"), "<nl>") {
		line = strings.TrimSpace(line)
		tokens := cellMarker.FindAllStringIndex(line, -1)
		if len(tokens) == 0 || tokens[0][0] != 0 || width != 0 && len(tokens) != width {
			return "", false
		}
		width = len(tokens)
		row := make([]string, width)
		for x, pos := range tokens {
			end := len(line)
			if x+1 < width {
				end = tokens[x+1][0]
			}
			row[x] = strings.TrimSpace(line[pos[0]:end])
			switch row[x] {
			case "<lcel>", "<ucel>", "<xcel>":
				spans = true
			}
		}
		rows = append(rows, row)
	}
	if spans {
		return otslSpans(rows)
	}
	var lines []string
	for y, row := range rows {
		for x, cell := range row {
			value, ok := cellValue(cell)
			if !ok {
				return "", false
			}
			row[x] = strings.ReplaceAll(value, "|", "\\|")
		}
		lines = append(lines, "| "+strings.Join(row, " | ")+" |")
		if y == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", width))
		}
	}
	return strings.Join(lines, "\n"), true
}

func otslSpans(rows [][]string) (string, bool) {
	var html strings.Builder
	html.WriteString("<table>\n")
	for y, row := range rows {
		html.WriteString("<tr>")
		for x, cell := range row {
			if cell == "" {
				continue
			}
			value, ok := cellValue(cell)
			if !ok {
				return "", false
			}
			right, bottom := x+1, y+1
			for right < len(row) && row[right] == "<lcel>" {
				right++
			}
			for bottom < len(rows) && rows[bottom][x] == "<ucel>" {
				bottom++
			}
			// Mark each rectangle as consumed. A missing interior marker,
			// dangling extension, or overlapping span invalidates the grid.
			for _, r := range rows[y+1 : bottom] {
				for _, v := range r[x+1 : right] {
					if v != "<xcel>" {
						return "", false
					}
				}
				clear(r[x:right])
			}
			clear(row[x+1 : right])
			html.WriteString("<td")
			if right > x+1 {
				fmt.Fprintf(&html, " colspan=\"%d\"", right-x)
			}
			if bottom > y+1 {
				fmt.Fprintf(&html, " rowspan=\"%d\"", bottom-y)
			}
			html.WriteString(">" + value + "</td>")
		}
		html.WriteString("</tr>\n")
	}
	html.WriteString("</table>")
	return html.String(), true
}
