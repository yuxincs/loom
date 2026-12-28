package runner

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yuxincs/loom/e2e/internal/check"
)

// Perform returns observations from the real client. Drivers are never given
// the expected output, including for the synthetic search corpus.
type Perform func(scenario string, input Object) Object

func Run(target string, lib *Library, suite *Suite, perform Perform) {
	var quality searchQuality
	var misses []string
	for _, scenario := range suite.Scenarios {
		start := time.Now()
		previousMisses := len(misses)
		record(lib.Root, target, scenario.ID, nil)
		label := fmt.Sprintf("[%s] %s", target, scenario.ID)
		check.Run(label+" open library", func() {
			initial := perform(scenario.Name, Object{"action": "start", "ids": lib.IDs})
			check.Expect(initial["count"], len(lib.IDs), "initial document count")
		})
		state := scenarioState{lib: lib}
		for i, step := range scenario.Steps {
			context := fmt.Sprintf("%s step %d %s %s", label, i+1, step.Label, check.JSON(step.Input))
			check.Run(context, func() {
				action := check.String(step.Input["action"])
				var before int64
				if action == "reprocess" {
					before = ocrCount(lib)
				}
				observed := perform(scenario.Name, step.Input)
				if action == "open" && (step.Output["textContains"] != nil || step.Output["image"] != nil) {
					content := perform(scenario.Name, Object{"action": "read"})
					observed["text"], observed["images"] = content["text"], content["images"]
				}
				if action == "search" && len(suite.Sources) > 0 {
					if err := check.Catch(func() { quality.observe(&state, suite, step, observed) }); err != nil {
						fmt.Fprintf(os.Stderr, "%s: %v\n", context, err)
						misses = append(misses, step.Label)
					}
					return
				}
				state.compare(step, observed)
				if action == "reprocess" {
					check.That(ocrCount(lib) > before, "did not perform OCR")
				}
				switch action {
				case "upload", "merge", "editPages", "reprocess":
					count := len(lib.IDs)
					if state.created != 0 {
						count++
					}
					lib.Backend.Wait(count, 30)
				}
			})
		}
		check.Run(label+" restore library", lib.VerifyCorpus)
		if scenario.Setup {
			// Publish IDs to the diagnostic adapters only after checking
			// every original, its transcript and all indexed chunks.
			tmp := filepath.Join(lib.Root, "plan.new")
			check.OK(os.WriteFile(tmp, check.JSON(Object{"documents": lib.IDs}), 0600))
			check.OK(os.Rename(tmp, filepath.Join(lib.Root, "plan.json")))
		}
		if len(misses) != previousMisses {
			continue
		}
		seconds := time.Since(start).Seconds()
		record(lib.Root, target, scenario.ID, &seconds)
		fmt.Printf("[%s] passed %s (%d steps, %.2fs)\n", target, scenario.ID, len(scenario.Steps), seconds)
	}
	quality.report(target)
	check.That(len(misses) == 0, "[%s] %d search cases failed: %s", target, len(misses), strings.Join(misses, ", "))
}

func ocrCount(lib *Library) int64 {
	for _, metric := range check.Rows(lib.Backend.JSON("/metrics")["metrics"]) {
		if metric["name"] == "ocr" {
			return check.Int(metric["count"])
		}
	}
	check.That(false, "missing OCR count")
	return 0
}

type scenarioState struct {
	lib     *Library
	created int64
}

func (s *scenarioState) alias(actual any) string {
	id := check.Int(actual)
	if id > 0 && id == s.created {
		return Created
	}
	for name, stored := range s.lib.IDs {
		if stored == id {
			return name
		}
	}
	check.That(false, "unrecognized document ID %d", id)
	return ""
}

func (s *scenarioState) bind(step Step, observed Object) {
	id := check.Int(observed["document"])
	check.That(id > 0, "invalid document ID %d", id)
	file, _ := step.Input["file"].(string)
	name := s.lib.Uploads[file]
	if previous := s.lib.IDs[name]; previous != 0 {
		check.That(previous == id, "repeated upload of %s returned a different ID", name)
		return
	}
	for _, existing := range s.lib.IDs {
		check.That(existing != id, "fixture already has ID %d", id)
	}
	if name != "" {
		s.lib.IDs[name] = id
	} else {
		check.That(s.created == 0 || s.created == id, "repeated upload returned a different ID")
		s.created = id
	}
}

func (s *scenarioState) compare(step Step, observed Object) {
	action := step.Input["action"]
	if action == "upload" || action == "merge" {
		s.bind(step, observed)
	}
	for field, expected := range step.Output {
		switch field {
		case "textContains":
			text := check.String(observed["text"])
			check.That(strings.Contains(text, check.String(expected)), "missing %q in %.300q", expected, text)
		case "image":
			images := check.Array(observed["images"])
			check.That(slices.Contains(images, expected), "missing image %s, observed %v", expected, images)
		case "document":
			check.Expect(s.alias(observed[field]), expected, field)
		case "documents", "hits":
			// Compare membership without dropping repeated IDs. A search
			// with N relevant documents considers only its first N results.
			got := []string{}
			for _, id := range check.Array(observed[field]) {
				got = append(got, s.alias(id))
			}
			want := stringsOf(expected)
			if field == "hits" {
				got = got[:min(len(got), len(want))]
			}
			slices.Sort(got)
			slices.Sort(want)
			check.Expect(got, want, field)
		default:
			check.Expect(observed[field], expected, field)
		}
	}
	if action == "deleteCreated" {
		s.created = 0
	}
}

func stringsOf(v any) []string {
	a := check.Array(v)
	names := make([]string, len(a))
	for i, item := range a {
		names[i] = check.String(item)
	}
	return names
}

// Check retrieval against independent human-readable labels, and client
// ordering against the provider's scores. Report final quality against the
// labels too, even when --strict-ranking is off.
type searchQuality struct {
	queries, relevant, retrievedFirst, retrieved, shownFirst, shown, ideal int
	deviations                                                             []string
}

func matches(answers, candidates []string) int {
	count := 0
	for _, name := range answers {
		if slices.Contains(candidates, name) {
			count++
		}
	}
	return count
}

func (q *searchQuality) observe(state *scenarioState, suite *Suite, step Step, observed Object) {
	answers := stringsOf(step.Output["hits"])
	query := check.String(step.Input["query"])
	lib := state.lib
	hits := check.Array(observed["hits"])
	check.That(len(hits) >= 2, "expected at least two displayed results, got %d", len(hits))
	displayed := []string{state.alias(hits[0]), state.alias(hits[1])}
	check.That(displayed[0] != displayed[1], "duplicate displayed result %s", displayed[0])
	titles := map[string]string{}
	for _, doc := range suite.Sources {
		titles[doc.Title()] = doc.Name()
	}
	type candidate struct {
		name  string
		exact bool
		score float32
	}
	var pool []candidate
	seen := map[string]bool{}
	for _, batch := range lib.Runtime.Scores() {
		if !strings.EqualFold(batch.Query, query) {
			continue
		}
		for _, row := range batch.Rows {
			name, ok := titles[row.Title]
			check.That(ok && !seen[name], "unknown or repeated title %q in rerank request", row.Title)
			seen[name] = true
			pool = append(pool, candidate{name, strings.EqualFold(row.Title, query), row.Score})
		}
	}
	check.That(len(pool) >= 2 && len(pool) == min(len(lib.IDs), 50), "missing reranking candidates (%d)", len(pool))
	first := []string{pool[0].name, pool[1].name}
	found := matches(answers, first)
	q.queries++
	q.relevant += len(answers)
	q.retrievedFirst += matches(answers, first[:1])
	q.retrieved += found
	q.shownFirst += matches(answers, displayed[:1])
	q.shown += matches(answers, displayed)
	ideal := matches(answers, displayed[:len(answers)]) == len(answers)
	if ideal {
		q.ideal++
	} else {
		q.deviations = append(q.deviations, step.Label)
	}
	check.That(found == len(answers), "expected %v in first two retrieved, got %v", answers, first)

	// Exact titles are pinned. Ties preserve retrieval order.
	slices.SortStableFunc(pool, func(a, b candidate) int {
		if a.exact == b.exact {
			return cmp.Compare(b.score, a.score)
		}
		if a.exact {
			return -1
		}
		return 1
	})
	check.Expect(displayed, []string{pool[0].name, pool[1].name}, "provider order")
	check.That(!suite.StrictRanking || ideal, "relevant %v, client showed %v", answers, displayed)
}

func (q *searchQuality) report(target string) {
	if q.queries == 0 {
		return
	}
	fmt.Printf("[%s] retrieval Hit@1 %d/%d, relevant in first two %d/%d\n", target, q.retrievedFirst, q.queries, q.retrieved, q.relevant)
	fmt.Printf("[%s] displayed Hit@1 %d/%d, relevant in first two %d/%d, ideal result sets %d/%d\n", target, q.shownFirst, q.queries, q.shown, q.relevant, q.ideal, q.queries)
	if len(q.deviations) > 0 {
		fmt.Printf("[%s] final ranking misses: %s\n", target, strings.Join(q.deviations, ", "))
	}
}
