package regressions

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func namesFor(lib *runner.Library, response Object) []string {
	names := []string{}
	ids := map[int64]string{}
	for name, id := range lib.IDs {
		ids[id] = name
	}
	for _, doc := range check.Rows(response["documents"]) {
		name := ids[check.Int(doc["id"])]
		check.That(name != "", "unexpected document ID %v", doc["id"])
		names = append(names, name)
	}
	return names
}

func top(result Object, total int, id int64) Object {
	rows := check.Rows(result["documents"])
	check.That(len(rows) > 0 && check.Int(result["total"]) == int64(total) && check.Int(rows[0]["id"]) == id,
		"expected %d results with %d first, got %s", total, id, check.JSON(result))
	return rows[0]
}

func snippetRange(detail, hit Object) (int64, string) {
	text := []rune(check.String(detail["content"]))
	span := check.Obj(hit["snippet_range"])
	start, end := check.Int(span["start"]), check.Int(span["end"])
	check.That(start >= 0 && start < end && end <= int64(len(text)), "bad snippet range %v", span)
	return start, string(text[start:end])
}

func semantic(query string) Object { return Object{"q": query, "semantic": true} }

func search(lib *runner.Library) {
	app := lib.Backend
	var results, first []Object
	for _, item := range [][2]string{
		{"March electricity", "march"}, {"bike brake adjustment", "bicycle"}, {"lodging Lisbon", "hotel"},
		{"Orchard Power Invoice", "january"}, {"Rain gauge", "ledger"},
	} {
		query, expected := item[0], item[1]
		result := app.Search(semantic(query))
		absent(result, "types")
		for _, row := range check.Rows(result["documents"]) {
			absent(row, "type")
			check.Expect(row["collection_ids"], []any{}, "collections")
		}
		ordered := namesFor(lib, result)
		check.That(len(ordered) == len(lib.Docs) && ordered[0] == expected, "query %q: %v", query, ordered)
		hit := check.Rows(result["documents"])[0]
		detail := app.JSON(fmt.Sprintf("/documents/%d", check.Int(hit["id"])))
		check.Expect(hit["detail_revision"], detail["detail_revision"], "detail revision")
		snippet := check.String(hit["snippet"])
		start, marked := snippetRange(detail, hit)
		check.That(strings.HasSuffix(snippet, marked), "missing highlighted text in snippet")
		if expected == "march" {
			check.That(start == 0 && snippet == "Orchard Power March\n"+marked, "title consumed OCR offsets")
		}
		if expected == "ledger" {
			pages := check.Rows(detail["page_ranges"])
			check.That(len(pages) >= 2 && start >= check.Int(pages[1]["start"]) && marked == snippet && strings.Contains(marked, "Rain gauge"), "missing second-page match")
		}
		first = append(first, Object{"q": query, "first": ordered[0]})
		page := app.Search(Object{"q": query, "semantic": true, "offset": 1, "limit": 2})
		check.Expect(namesFor(lib, page), ordered[1:3], "search range")
		results = append(results, Object{"q": query, "matches": ordered, "snippet": snippet})
	}
	snapshot("library", "top_matches", first)
	reranks := lib.Runtime.Reranks.Calls()
	check.Expect(len(reranks), 10, "rerank calls")
	for i := 0; i < len(reranks); i += 2 {
		check.Expect(reranks[i], reranks[i+1], "unchanged rerank pool across pages")
	}
	for _, q := range []string{"AC-105", "doesnotexist"} {
		filter := Object{"q": q}
		row := app.Search(filter)
		results = append(results, Object{"filter": filter, "matches": namesFor(lib, row), "total": row["total"]})
	}
	for _, query := range []string{"?sort=title", fmt.Sprintf("?ids=%d,%d&sort=title", lib.IDs["march"], lib.IDs["hotel"]), "?collection=9999"} {
		row := app.JSON("/documents" + query)
		results = append(results, Object{"filter": query, "matches": namesFor(lib, row), "total": row["total"]})
	}
	snapshot("library", "search", results)
	searchPrivacy(lib)
}

// Disable redirect following for probes that must reach the specified route.
func direct(app *runner.Backend, req *http.Request, status int) runner.Response {
	c := *app.HTTP
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return runner.Do(&c, req, status)
}

func searchPrivacy(lib *runner.Library) {
	app := lib.Backend
	base := strings.TrimSuffix(app.URL, runner.APIPrefix)
	body := Object{"q": "  +\"VIOLET-71\"&%#? 🪴  "}
	rejected := func(req *http.Request) {
		r := direct(app, req, 400)
		check.Expect(r.Header.Get("Cache-Control"), "private, no-store", "error cache policy")
		check.String(r.JSON()["detail"])
		check.That(!bytes.Contains(r.Body, []byte("private_probe")), "query leaked in search error")
	}
	for _, prefix := range []string{runner.APIPrefix, "/api"} {
		docs := base + prefix + "/documents"
		post := func(query string) *http.Request {
			req := check.Must(http.NewRequest("POST", docs+"/search"+query, bytes.NewReader(check.JSON(body))))
			req.Header.Set("Content-Type", "application/json")
			return req
		}
		r := direct(app, post(""), 200)
		check.Expect(r.Header.Get("Cache-Control"), "private, no-store", "search cache policy")
		top(r.JSON(), 1, lib.IDs["bicycle"])
		for _, query := range []string{"q=private_probe", "%71=private_probe", "q=", "semantic=true", "semantic=false", "semantic="} {
			rejected(check.Must(http.NewRequest("GET", docs+"?"+query, nil)))
		}
		rejected(post("?q=private_probe"))
		rejected(post("?limit=1"))
	}
	raw := func(contentType, data string) {
		req := check.Must(http.NewRequest("POST", app.URL+"/documents/search", strings.NewReader(data)))
		req.Header.Set("Content-Type", contentType)
		rejected(req)
	}
	raw("application/x-www-form-urlencoded", "q=private_probe")
	raw("application/json", `{"q":"private_probe"`)
	raw("application/json", `{"q":"private_probe"`+strings.Repeat(" ", 64*1024)+"}")
	for _, invalid := range []any{
		Object{}, []string{"private_probe"}, Object{"q": nil}, Object{"q": " \n\t "},
		Object{"q": strings.Repeat("界", 257)}, Object{"q": " " + strings.Repeat("界", 256)},
		Object{"q": "private_probe", "extra": true}, Object{"q": "private_probe", "ids": strings.Repeat("1", 8193)},
		Object{"q": "April", "semantic": "private_probe"}, Object{"q": "private_probe", "collection": 0},
		Object{"q": "private_probe", "offset": -1}, Object{"q": "private_probe", "limit": 101}, Object{"q": "private_probe", "sort": "private_probe"},
	} {
		rejected(app.SearchRequest(invalid))
	}
	app.Search(Object{"q": strings.Repeat("界", 256)})
	app.Search(semantic("private_probe"))
	check.That(!strings.Contains(app.Log(), "private_probe"), "search term in backend log")
}

func metric(report Object, name string) Object {
	for _, row := range check.Rows(report["metrics"]) {
		if row["name"] == name {
			return row
		}
	}
	check.That(false, "missing %s latency samples", name)
	return nil
}

func countMetric(app *runner.Backend, name string) int64 {
	return check.Int(metric(app.JSON("/metrics"), name)["count"])
}

func metrics(lib *runner.Library) {
	app := lib.Backend
	for _, ms := range []int{50, 10, 40, 30, 20} {
		app.Send("POST", "/metrics/search", Object{"duration_ms": ms}, 204)
	}
	for _, invalid := range []Object{{"duration_ms": -1}, {"duration_ms": 4, "query": "sensitive"}} {
		app.Do(app.Request("POST", "/metrics/search", invalid), 400)
	}
	report := app.JSON("/metrics")
	check.That(report["unit"] == "ms" && check.Int(report["pending_chunks"]) == 0, "unexpected metric state")
	rows := check.Rows(report["metrics"])
	check.Expect(len(rows), 5, "latency family count")
	for _, row := range rows {
		check.That(check.Int(row["count"]) > 0, "empty latency sample %s", row["name"])
		prev := 0.0
		for _, field := range []string{"p25", "p50", "p75", "p90", "p99"} {
			ms, ok := row[field].(float64)
			check.That(ok && !math.IsInf(ms, 0) && ms >= prev, "invalid %s percentiles: %v", field, row)
			prev = ms
		}
	}
	snapshot("library", "search_metrics", metric(report, "search"))
}
