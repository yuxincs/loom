package runner

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
)

const Created = "$created"

var slug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// The launcher validates a single immutable selection. Only the IDs and one
// input at a time leave the Go worker for a platform adapter.
type Suite struct {
	Scenarios     []Scenario
	Diagnostics   bool
	Sources       []fixtures.SearchDocument
	StrictRanking bool
}

type Scenario struct {
	ID string
	Journey
}

type Journey struct {
	Name  string `json:"name"`
	Setup bool   `json:"setup"`
	Steps []Step `json:"steps"`
}

type Step struct {
	Label  string `json:"label,omitempty"`
	Input  Object `json:"input"`
	Output Object `json:"output"`
}

func Load(ids []string, sharedOnly, searchCorpus bool) *Suite {
	s := &Suite{Diagnostics: len(ids) == 0 && !sharedOnly && !searchCorpus}
	if searchCorpus {
		s.loadSearch()
	} else {
		s.loadStandard()
	}
	slices.SortFunc(s.Scenarios, func(a, b Scenario) int {
		if a.Setup == b.Setup {
			return strings.Compare(a.ID, b.ID)
		}
		if a.Setup {
			return -1
		}
		return 1
	})
	check.That(len(s.Scenarios) > 0 && s.Scenarios[0].Setup && (len(s.Scenarios) == 1 || !s.Scenarios[1].Setup), "exactly one scenario must have setup=true")
	for _, id := range ids {
		check.That(slices.ContainsFunc(s.Scenarios, func(s Scenario) bool { return s.ID == id }), "unknown scenario %q. Run again with --list to see available scenarios", id)
	}
	if len(ids) > 0 {
		s.Scenarios = slices.DeleteFunc(s.Scenarios, func(s Scenario) bool { return !s.Setup && !slices.Contains(ids, s.ID) })
	}
	return s
}

func (s *Suite) loadStandard() {
	dir := "e2e/scenarios"
	for _, entry := range check.Must(os.ReadDir(dir)) {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		id := fixtures.Stem(entry.Name())
		path := filepath.Join(dir, entry.Name())
		check.That(entry.Type().IsRegular() && slug.MatchString(id), "invalid scenario file %s", path)
		check.Run(path, func() {
			journey := check.Strict[Journey](check.Must(os.ReadFile(path)))
			journey.validate()
			s.Scenarios = append(s.Scenarios, Scenario{id, journey})
		})
	}
}

// Fields are checked in both directions. No adapter receives an expected
// value, and no misspelled expectation can silently change test coverage.
var actions = map[string]struct{ inputs, outputs string }{
	"search":           {"query", "document textContains hits"},
	"open":             {"document", "document title textContains image"},
	"read":             {"", "textContains image"},
	"collect":          {"name", "collection"},
	"createCollection": {"name description", "collection"},
	"relaunch":         {"", "count"},
	"checkCollection":  {"name", "documents count"},
	"deleteCollection": {"name", "count"},
	"page":             {"number", "page"},
	"reprocess":        {"", "document title"},
	"upload":           {"file title", "document title duplicate"},
	"inspectScan":      {"", "orientation originalOrientation"},
	"checkDuplicate":   {"", "document"},
	"duplicates":       {"", "documents count"},
	"deleteCreated":    {"", "count"},
	"merge":            {"documents", "document title"},
	"editPages":        {"order", "document title"},
}

func (j Journey) validate() {
	check.That(strings.TrimSpace(j.Name) != "" && len(j.Steps) > 0, "empty scenario")
	files := map[string]bool{}
	for _, file := range fixtures.Files() {
		files[file] = true
	}
	created := false
	for i, step := range j.Steps {
		check.Run(fmt.Sprintf("step %d %s", i+1, check.JSON(step.Input)), func() {
			if j.Setup {
				file := check.String(step.Input["file"])
				check.That(step.Input["action"] == "upload" && files[file], "unexpected or repeated setup file %q", file)
				delete(files, file)
			}
			created = step.validate(created)
		})
	}
	check.That(!j.Setup || len(files) == 0, "missing setup uploads %v", slices.Sorted(maps.Keys(files)))
	check.That(!created, "deleteCreated must remove the temporary document")
}

func (s Step) validate(created bool) bool {
	action := check.String(s.Input["action"])
	spec, ok := actions[action]
	check.That(ok, "unknown action %q", action)
	inputs := strings.Fields(spec.inputs)
	for field := range s.Input {
		check.That(field == "action" || slices.Contains(inputs, field), "unexpected %s input %q", action, field)
	}
	for _, field := range inputs {
		switch field {
		case "title":
			if _, ok := s.Input[field]; !ok {
				s.Input[field] = ""
			}
			check.String(s.Input[field])
		case "number":
			check.That(check.Int(s.Input[field]) > 0, "page numbers start at one")
		case "documents", "order":
			check.Array(s.Input[field])
		default:
			check.String(s.Input[field])
		}
	}
	regular := func(name string) bool {
		return slices.ContainsFunc(fixtures.Files(), func(file string) bool { return fixtures.Stem(file) == name })
	}
	known := func(v any) string {
		name := check.String(v)
		check.That(regular(name) || created && name == Created, "unknown document %q", name)
		return name
	}
	switch action {
	case "open":
		known(s.Input["document"])
	case "upload":
		file := check.String(s.Input["file"])
		if file == fixtures.Scan {
			created = true
		} else {
			check.That(slices.Contains(fixtures.Files(), file), "unknown upload file %q", file)
		}
	case "merge":
		check.That(!created, "only one temporary document may be open at a time")
		docs := check.Array(s.Input["documents"])
		check.That(len(docs) >= 2, "merge needs at least two documents")
		seen := map[string]bool{}
		for _, doc := range docs {
			name := check.String(doc)
			check.That(regular(name) && !seen[name], "unknown or repeated source %s", name)
			seen[name] = true
		}
		created = true
	case "editPages":
		order := check.Array(s.Input["order"])
		seen := map[int64]bool{}
		check.That(len(order) > 0, "empty page order")
		for _, v := range order {
			n := check.Int(v)
			check.That(n > 0 && !seen[n], "invalid page order")
			seen[n] = true
		}
		fallthrough
	case "inspectScan", "checkDuplicate":
		check.That(created, "step needs a temporary document")
	case "deleteCreated":
		check.That(created, "no temporary document to delete")
		created = false
	}
	check.That(len(s.Output) > 0, "supply at least one expected output")
	for field, value := range s.Output {
		check.That(slices.Contains(strings.Fields(spec.outputs), field), "unexpected %s output %s, expected one of %s", action, field, spec.outputs)
		switch field {
		case "count":
			check.That(check.Int(value) >= 0, "negative count")
		case "page":
			check.That(check.Int(value) > 0, "invalid page")
		case "duplicate":
			_, ok := value.(bool)
			check.That(ok, "expected boolean duplicate")
		case "orientation", "originalOrientation":
			check.That(value == "portrait" || value == "landscape" || value == "square", "unknown orientation %v", value)
		case "document":
			known(value)
		case "documents", "hits":
			names := check.Array(value)
			check.That(field != "hits" || len(names) >= 1 && len(names) <= 2, "expected one or two leading hits")
			seen := map[string]bool{}
			for _, v := range names {
				name := known(v)
				check.That(!seen[name], "repeated document %s", name)
				seen[name] = true
			}
			if count, ok := s.Output["count"]; ok {
				check.Expect(count, len(names), "document count")
			}
		default:
			check.That(strings.TrimSpace(check.String(value)) != "", "empty expected %s", field)
		}
	}
	return created
}
