package main

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Keep the printed spelling and surrounding label, including ambiguous
// numeric dates. Selection never guesses a calendar date.
const (
	metadataMonth = `(?:jan(?:uary|vier|uar)?|ene(?:ro)?|feb(?:ruary|rero|ruar)?|f[ée]vr(?:ier)?|` +
		`mar(?:ch|s|zo)?|m[äa]rz|apr(?:il)?|avr(?:il)?|abr(?:il)?|` +
		`may(?:o)?|mai|jun(?:e|io|i)?|juin|jul(?:y|io|i)?|juil(?:let)?|` +
		`aug(?:ust)?|ao[uû]t|ago(?:sto)?|sep(?:t(?:ember|embre|iembre)?)?|` +
		`o[ck]t(?:ober|obre|ubre)?|nov(?:ember|embre|iembre)?|` +
		`de[cz](?:ember)?|déc(?:embre)?|dic(?:iembre)?)\.?`
	metadataYear = `(?:19|20)[0-9]{2}`
	dateSep      = `[\s\pZ]*[-./][\s\pZ]*`
	dateJoin     = `(?:[\s\pZ,.-]+(?:de[\s\pZ]+)?)`
	cueStart     = `(?:^|[^\pL\pN_])`
	cueEnd       = `(?:$|[^\pL\pN_])`
)

var (
	printedDate = regexp.MustCompile(`(?i)` + metadataYear + `\s*年\s*[0-9]{1,2}\s*月\s*[0-9]{1,2}\s*[日号]?|` +
		metadataYear + dateSep + `[0-9]{1,2}` + dateSep + `[0-9]{1,2}|` +
		`[0-9]{1,2}` + dateSep + `[0-9]{1,2}` + dateSep + `(?:` + metadataYear + `|[0-9]{2})|` +
		`[0-9]{1,2}(?:st|nd|rd|th|er)?` + dateJoin + metadataMonth + dateJoin + metadataYear + `|` +
		metadataMonth + dateJoin + `[0-9]{1,2}(?:st|nd|rd|th)?` + dateJoin + metadataYear)
	issueCue = regexp.MustCompile(`(?i)` + cueStart + `(issu(?:ed|e|ance)|` +
		`(?:statement|invoice|receipt|bill|purchase|transaction|sale)\s+date|` +
		`date\s+of\s+(?:sale|purchase|transaction)|purchased|billed|paid\s+on|dated|` +
		`emisi[oó]n|expedici[oó]n|emitid[ao]|compra|[ée]mis(?:e|sion)?|facturation|achat|` +
		`ausgestellt|ausstellung(?:sdatum)?|rechnungsdatum|belegdatum|kaufdatum)` + cueEnd +
		`|開票|开票|出具|签发|交易日|購買日|購入日|領収日|発行|發行`)
	otherCue = regexp.MustCompile(`(?i)` + cueStart + `(due|deadline|pay\s+by|expir\w*|deliver\w*|shipp\w*|` +
		`dispatch\w*|service|coverage|period|valid\w*|effective|event|printed|print|generated|` +
		`appointment|previous|revision|inspection|posting|posted|activity|scheduled|` +
		`vencimiento|entrega|impresi[oó]n|[ée]ch[ée]ance|livraison|impression|` +
		`f[äa]llig\w*|zahlbar|liefer\w*|druck\w*)` + cueEnd +
		`|到期|截止|付款期限|有效|期日|印刷|打印|配送|利用日|締切`)
	metadataRow    = regexp.MustCompile(`(?i)<tr\b[^>]*>`)
	metadataCell   = regexp.MustCompile(`(?i)<td\b[^>]*>`)
	metadataHeader = regexp.MustCompile(`(?is)<th\b[^>]*>(.*?)</th>`)
)

func metadataHTMLColumn(before string) (string, bool) {
	if !strings.Contains(before, "<") {
		return "", false
	}
	if i := strings.LastIndex(before, "</table>"); i >= 0 {
		before = before[i+len("</table>"):]
	}
	rows := metadataRow.FindAllStringIndex(before, -1)
	if len(rows) == 0 {
		return "", false
	}
	last := rows[len(rows)-1]
	row := before[last[1]:]
	cells := metadataCell.FindAllStringIndex(row, -1)
	if len(cells) == 0 || strings.Contains(row[cells[len(cells)-1][1]:], "</td>") {
		return "", false
	}
	headers := metadataRow.Split(before[:last[0]], -1)
	for i := len(headers) - 1; i >= 0; i-- {
		labels := metadataHeader.FindAllStringSubmatch(headers[i], -1)
		if len(labels) >= len(cells) {
			return labels[len(cells)-1][1], true
		}
		if len(labels) > 0 {
			break
		}
	}
	return "", false
}

func metadataSuffix(s string, n int) string {
	start := max(0, len(s)-n)
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// In a table use only the date's own column. Bound the lookback for
// pathological single-line exports containing thousands of dates.
func dateLabel(text string, start int) string {
	before := metadataSuffix(text[:start], 4096)
	if label, ok := metadataHTMLColumn(before); ok {
		return label
	}
	prior, row := "", before
	if i := strings.LastIndexByte(before, '\n'); i >= 0 {
		prior, row = before[:i], before[i+1:]
	}
	if col := strings.Count(row, "|"); col != 0 {
		lines := strings.Split(strings.TrimSuffix(prior, "\n"), "\n")
		for i := len(lines) - 1; i > 0 && i > len(lines)-24; i-- {
			line := strings.TrimSuffix(lines[i], "\r")
			if !strings.Contains(line, "|") {
				break
			}
			if strings.Contains(line, "---") && strings.Trim(line, "|-: \t") == "" {
				cells := strings.Split(lines[i-1], "|")
				if col < len(cells) {
					return cells[col]
				}
				break
			}
		}
	}
	if strings.IndexFunc(row, isAlphanumeric) < 0 {
		lines := strings.Split(metadataSuffix(before, 128), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.IndexFunc(lines[i], isAlphanumeric) >= 0 {
				return lines[i]
			}
		}
		return ""
	}
	return metadataSuffix(row, 128)
}

func datePriority(text string, start int) int {
	label := dateLabel(text, start)
	last := func(pattern *regexp.Regexp) int {
		matches := pattern.FindAllStringIndex(label, -1)
		if len(matches) == 0 {
			return -1
		}
		return matches[len(matches)-1][1]
	}
	positive, negative := last(issueCue), last(otherCue)
	if positive > negative {
		return 2
	}
	if positive < negative {
		return 0
	}
	return 1
}
