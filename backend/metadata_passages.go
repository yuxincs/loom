package main

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	metadataBudget  = 12000
	metadataPassage = 768
	metadataGap     = "\n\n[…]\n\n"
)

var metadataIdentity = regexp.MustCompile(`(?i)` + cueStart +
	`(subject|issuer|issued\s+by|from|title|purpose|regarding|objet|émetteur|asunto|emisor|betreff|aussteller)\s*[:：\-]|` +
	cueStart + `(invoice|receipt|statement|notice|agreement|certificate|report|renewal|` +
	`facture|relevé|attestation|factura|recibo|rechnung|bescheid|quittung)` + cueEnd +
	`|件名|主旨|主题|標題|标题|請求書|領収書|通知書|发票|發票|收据|收據|对账单`)

type metadataBlock struct {
	start, end, score, count int
}

func metadataBlockSize(rest string) int {
	piece := bytePrefix(rest, metadataPassage)
	for i := 0; i < len(piece); {
		at := strings.Index(piece[i:], "\n\n")
		if at < 0 {
			break
		}
		at += i
		prefix := strings.TrimRightFunc(piece[:at], unicode.IsSpace)
		// Form values often start on a new line after a colon.
		if !strings.HasSuffix(prefix, ":") && !strings.HasSuffix(prefix, "：") {
			return at + 2
		}
		i = at + 2
	}
	if len(piece) != len(rest) {
		if i := strings.LastIndexByte(piece, '\n'); i >= 0 {
			return i + 1
		}
		if i := strings.LastIndexByte(piece, ' '); i >= 0 {
			return i + 1
		}
	}
	return len(piece)
}

func nextPrintedDate(text string, from int) (int, int) {
	digit := func(b byte) bool { return b >= '0' && b <= '9' }
	for from < len(text) {
		match := printedDate.FindStringIndex(text[from:])
		if match == nil {
			break
		}
		a, b := from+match[0], from+match[1]
		if (a == 0 || !digit(text[a-1])) && (b == len(text) || !digit(text[b])) {
			return a, b
		}
		from = b
	}
	return len(text), len(text)
}

func rankMetadataBlock(block string, date int, first, last bool) (string, int) {
	if block == "" {
		return "", 0
	}
	allImages := true
	score, lines := 0, 0
	for raw := range strings.Lines(block) {
		lines++
		line := strings.TrimLeftFunc(raw, unicode.IsSpace)
		allImages = allImages && strings.HasPrefix(line, "![")
		switch {
		case strings.HasPrefix(line, "# "):
			score = max(score, 10)
		case strings.HasPrefix(line, "## "):
			score = max(score, 7)
		case strings.HasPrefix(line, "### "):
			score = max(score, 4)
		}
	}
	if allImages {
		return "", 0
	}
	identity := metadataIdentity.MatchString(block)
	// Keep distinct periods on recurring statements. Deduplicate furniture
	// and ledger templates even when amounts and page numbers change.
	var signature string
	if identity || date == 2 || strings.HasPrefix(block, "# ") {
		signature = strings.ToLower(block)
	} else {
		signature = strings.Map(func(c rune) rune {
			if isAlphabetic(c) {
				return unicode.ToLower(c)
			}
			return -1
		}, block)
	}
	if identity {
		score += 9
	}
	if date == 2 {
		score += 14
	} else {
		score += date
	}
	if first {
		score += 3
	}
	if last {
		score++
	}
	if strings.HasPrefix(block, "|") && lines > 5 ||
		strings.HasPrefix(block, "<table") && strings.Count(block, "<tr") > 5 ||
		strings.HasPrefix(block, ">") {
		score -= 3
	}
	return signature, score
}

// Select passages before indexing, without a second embedding pass. Keep
// entire documents when short, or when no recurring template needs pruning.
func metadataExcerpt(text string) string {
	if len(text) <= 4096 {
		return text
	}
	unique := make(map[string]metadataBlock)
	repeated := false
	dateStart, dateEnd := nextPrintedDate(text, 0)
	for start := 0; start < len(text); {
		end := start + metadataBlockSize(text[start:])
		date := 0
		for dateStart < end {
			// Keep a multi-word date intact across the cutoff. The extra
			// allowance bounds pathological runs of OCR whitespace.
			end = max(end, min(dateEnd, len(bytePrefix(text, start+metadataPassage+128))))
			if date < 2 {
				date = max(date, datePriority(text, dateStart))
			}
			dateStart, dateEnd = nextPrintedDate(text, dateEnd)
		}
		signature, score := rankMetadataBlock(strings.TrimSpace(text[start:end]), date, start == 0, end == len(text))
		if signature != "" {
			best := unique[signature]
			if best.count == 0 || score > best.score {
				best.start, best.end, best.score = start, end, score
			}
			best.count++
			repeated = repeated || best.count >= 3
			unique[signature] = best
		}
		start = end
	}
	if len(text) <= metadataBudget && !repeated {
		return text
	}
	ranked := make([]metadataBlock, 0, len(unique))
	for _, b := range unique {
		b.score -= min(4, max(0, b.count-2)) * 3
		ranked = append(ranked, b)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].start < ranked[j].start
		}
		return ranked[i].score > ranked[j].score
	})
	remaining := metadataBudget
	var selected []metadataBlock
	for _, b := range ranked {
		if b.score < 0 && len(selected) > 0 {
			break
		}
		cost := b.end - b.start + len(metadataGap)
		if cost <= remaining {
			remaining -= cost
			selected = append(selected, b)
		}
	}
	if len(selected) == 0 {
		return bytePrefix(text, metadataBudget)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].start < selected[j].start })
	var out strings.Builder
	for i, b := range selected {
		if i > 0 && selected[i-1].end != b.start {
			out.WriteString(metadataGap)
		}
		out.WriteString(text[b.start:b.end])
	}
	return out.String()
}
