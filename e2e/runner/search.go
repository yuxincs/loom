package runner

import (
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
)

type searchCase struct {
	ID         string `json:"id"`
	Query      string `json:"query"`
	Difficulty string `json:"difficulty"`
	Answers    []struct {
		Document string `json:"document"`
		Page     int    `json:"page"`
		Quote    string `json:"quote"`
	} `json:"answers"`
	Distractors []string `json:"distractors"`
}

func pageCount(path string) int {
	f := check.Must(os.Open(path))
	defer f.Close()
	if filepath.Ext(path) == ".pdf" {
		cfg := model.NewStatelessConfiguration()
		cfg.Offline = true
		return check.Must(api.PageCount(context.Background(), f, cfg))
	}
	_, _, err := image.DecodeConfig(f)
	check.OK(err)
	return 1
}

func sources(dir, group string) map[string]fixtures.SearchDocument {
	originals := map[string]string{}
	transcripts := map[string][]string{}
	for _, entry := range check.Must(os.ReadDir(dir)) {
		file := entry.Name()
		check.That(entry.Type().IsRegular(), "expected a regular file in %s", group)
		if file == "cases.json" {
			continue
		}
		name := fixtures.Stem(file)
		check.That(slug.MatchString(name) && name != "scan", "invalid fixture name %s", file)
		switch filepath.Ext(file) {
		case ".pdf", ".png", ".jpg":
			check.That(originals[name] == "", "two originals for %s", name)
			originals[name] = file
		case ".md":
			text := string(check.Must(os.ReadFile(filepath.Join(dir, file))))
			for _, page := range strings.Split(text, "\n<!-- page -->\n") {
				page = strings.TrimSpace(page)
				check.That(page != "" && !strings.Contains(page, "<!--"), "invalid page marker or blank page in %s", file)
				transcripts[name] = append(transcripts[name], page)
			}
		default:
			check.That(false, "unexpected search fixture %s", file)
		}
	}
	check.That(len(originals) > 0 && len(originals) == len(transcripts), "%s needs one original and one Markdown file per document", group)
	docs := map[string]fixtures.SearchDocument{}
	for name, file := range originals {
		pages := transcripts[name]
		count := pageCount(filepath.Join(dir, file))
		check.That(len(pages) > 0 && len(pages) == count, "%s has %d pages and %d transcripts", file, count, len(pages))
		doc := fixtures.SearchDocument{Group: group, File: file, Pages: pages}
		doc.Title()
		docs[name] = doc
	}
	return docs
}

func (c searchCase) verify(docs map[string]fixtures.SearchDocument) []any {
	check.That(slug.MatchString(c.ID) && c.Query != "" && c.Query == strings.TrimSpace(c.Query), "invalid case or query")
	check.That(len(c.Answers) >= 1 && len(c.Answers) <= 2 && c.Distractors != nil, "expected one or two relevant documents and a distractor list")
	seen := map[string]bool{}
	var hits []any
	for _, a := range c.Answers {
		d, ok := docs[a.Document]
		check.That(ok && !seen[a.Document], "unknown or repeated answer %s", a.Document)
		seen[a.Document] = true
		check.That(a.Page >= 1 && a.Page <= len(d.Pages), "page outside document %s", a.Document)
		check.That(strings.TrimSpace(a.Quote) != "" && strings.Contains(d.Pages[a.Page-1], a.Quote), "missing quote on %s page %d: %q", a.Document, a.Page, a.Quote)
		hits = append(hits, a.Document)
	}
	for _, other := range c.Distractors {
		_, ok := docs[other]
		check.That(ok && !seen[other], "unknown, repeated or relevant distractor %s", other)
		seen[other] = true
	}
	return hits
}

func (s *Suite) loadSearch() {
	root := "e2e/testdata/search"
	all := map[string]fixtures.SearchDocument{}
	queries := map[string]bool{}
	for _, entry := range check.Must(os.ReadDir(root)) {
		group := entry.Name()
		if group == "README.md" {
			continue
		}
		check.That(entry.IsDir() && slug.MatchString(group) && group != "upload-search", "invalid group %s", group)
		dir := filepath.Join(root, group)
		docs := sources(dir, group)
		cases := check.Strict[[]searchCase](check.Must(os.ReadFile(filepath.Join(dir, "cases.json"))))
		unique, covered := map[string]bool{}, map[string]bool{}
		counts := map[string]int{}
		scenario := Scenario{ID: group}
		for _, c := range cases {
			label := fmt.Sprintf("%s/%s (%s)", group, c.ID, c.Difficulty)
			check.Run(label, func() {
				hits := c.verify(docs)
				key := strings.ToLower(c.Query)
				check.That(!unique[c.ID] && !queries[key], "repeated case or query")
				unique[c.ID] = true
				queries[key] = true
				check.That(c.Difficulty == "easy" || c.Difficulty == "medium" || c.Difficulty == "hard", "unknown difficulty")
				counts[c.Difficulty]++
				if len(hits) == 1 {
					covered[check.String(hits[0])] = true
				}
				scenario.Steps = append(scenario.Steps, Step{label, Object{"action": "search", "query": c.Query}, Object{"hits": hits}})
			})
		}
		scenario.Name = fmt.Sprintf("Search %s (%d easy, %d medium, %d hard)", group, counts["easy"], counts["medium"], counts["hard"])
		s.Scenarios = append(s.Scenarios, scenario)
		for name, d := range docs {
			check.That(covered[name], "%s has no single-document query", name)
			_, ok := all[name]
			check.That(!ok, "repeated document %s", name)
			all[name] = d
		}
	}
	check.That(len(all) >= 2 && len(all) <= 100, "expected 2–100 search documents")
	titles := map[string]bool{}
	pages := 0
	setup := Scenario{ID: "upload-search"}
	setup.Setup = true
	for _, name := range slices.Sorted(maps.Keys(all)) {
		d := all[name]
		key := strings.ToLower(d.Title())
		check.That(!titles[key], "ambiguous first line in rerank requests for %s", name)
		titles[key] = true
		pages += len(d.Pages)
		s.Sources = append(s.Sources, d)
		setup.Steps = append(setup.Steps, Step{name, Object{"action": "upload", "file": d.File, "title": ""}, Object{"document": name, "title": d.Title(), "duplicate": false}})
	}
	setup.Name = fmt.Sprintf("Upload %d search documents (%d pages)", len(all), pages)
	s.Scenarios = append(s.Scenarios, setup)
}
