package regressions

import (
	"encoding/binary"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

const (
	small  = "qwen3-embedding-0.6b/last-l2-v1"
	large  = "qwen3-embedding-4b/last-l2-v1"
	custom = "fixture-embedding/l2-v1"
)

func awaitRelease(arrived <-chan *fixtures.Release) *fixtures.Release {
	select {
	case r := <-arrived:
		return r
	case <-time.After(5 * time.Second):
		check.That(false, "provider request did not arrive")
	}
	return nil
}

func awaitClosed(r *fixtures.Release) {
	select {
	case <-r.Done:
	case <-time.After(3 * time.Second):
		check.That(false, "provider connection remained open")
	}
}

// Stored vectors and source model IDs are intentionally absent from the API.
func vectors(app *runner.Backend, model string, dimensions int) {
	db := app.DB()
	defer db.Close()
	rows := check.Must(db.Query("SELECT model,vector FROM document_chunks"))
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id string
		var data []byte
		check.OK(rows.Scan(&id, &data))
		check.Expect(id, model, "stored embedding model")
		check.Expect(len(data), dimensions*4, "stored vector bytes")
		var norm float64
		for len(data) > 0 {
			v := float64(math.Float32frombits(binary.LittleEndian.Uint32(data)))
			norm += v * v
			data = data[4:]
		}
		check.That(math.Abs(norm-1) < 1e-5, "non-unit vector (squared norm %f)", norm)
		count++
	}
	check.OK(rows.Err())
	check.That(count > 0, "no stored vectors")
}

func models(lib *runner.Library) {
	routes(lib.Backend)
	vectors(lib.Backend, small, 1024)
	embeddingUpgrade(lib)
	titles(lib)
	roleSettings(lib)
}

func titles(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "labels"), lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	doc := lib.Doc("hotel")
	generated := func(content string) string {
		lib.Fixtures(Object{doc.Key(): Object{"pages": 1, "markdown": content}})
		id := app.Upload(doc)
		app.Wait(1, 10)
		detail := app.JSON(fmt.Sprintf("/documents/%d", id))
		check.Expect(detail["content"], strings.TrimSpace(content), "title source")
		app.Delete(id)
		return check.String(detail["title"])
	}
	var names []string
	for _, content := range []string{"Introduction\n## Report", "| Amount |\n| --- |\n| 30 |", "![logo](imgs/input/a.png)", `<img src="logo">`} {
		names = append(names, generated(content))
	}
	snapshot("library", "titles", names)
	late := "## Instructions\n" + strings.Repeat("Note\n", 32) + "# Final inspection\n"
	check.Expect(generated(late), "Final inspection", "late title")
}

func prompt(body Object) string {
	messages := check.Rows(body["messages"])
	check.That(len(messages) >= 2, "missing metadata prompt")
	return check.String(messages[1]["content"])
}

func lastEmbedding(rt *fixtures.Runtime) string {
	calls := rt.Embeddings.Calls()
	check.That(len(calls) > 0, "missing embedding request")
	return calls[len(calls)-1]
}

// Independent listeners detect requests, aliases or credentials sent to
// the wrong role. The OCR listener is covered by the recognition workflow.
func roleSettings(lib *runner.Library) {
	embeddings := fixtures.Start()
	defer embeddings.Close()
	reranker := fixtures.Start()
	defer reranker.Close()
	metadata := fixtures.Start()
	defer metadata.Close()
	root := filepath.Join(lib.Root, "configured")
	app := runner.Configured(root, lib.Runtime.URL, map[string]string{
		"LOOM_AI_URL":        "http://127.0.0.1:0",
		"LOOM_EMBEDDING_URL": embeddings.URL, "LOOM_EMBEDDING_MODEL": "fixture-embedding",
		"LOOM_EMBEDDING_QUERY_PREFIX": fixtures.Prefix, "LOOM_EMBEDDING_API_KEY": fixtures.ProviderKey("embedding"),
		"LOOM_RERANK_URL": reranker.URL, "LOOM_RERANK_MODEL": "fixture-rerank", "LOOM_RERANK_API_KEY": fixtures.ProviderKey("rerank"),
		"LOOM_METADATA_URL": metadata.URL, "LOOM_METADATA_MODEL": "fixture-title", "LOOM_METADATA_API_KEY": fixtures.ProviderKey("title"),
	})
	defer app.Stop()
	hotel := app.Upload(lib.Doc("hotel"))
	march := app.Upload(lib.Doc("march"))
	app.Wait(2, 10)
	detail := app.JSON(fmt.Sprintf("/documents/%d", hotel))
	check.Expect(detail["title"], "Fictional account summary", "generated title")
	check.Expect(app.JSON(fmt.Sprintf("/documents/%d", march))["title"], lib.Doc("march").Title, "manual title")
	found := false
	for _, call := range metadata.Metadata.Calls() {
		found = found || prompt(call) == detail["content"]
	}
	check.That(found, "no metadata request contained the complete short transcript")
	top(app.Search(semantic("Lodging")), 2, hotel)
	check.Expect(lastEmbedding(embeddings), fixtures.Prefix+"lodging", "query instruction")
	check.Expect(len(reranker.Reranks.Calls()), 1, "dedicated reranker calls")
	longMetadata(lib, app, metadata)
	vectors(app, custom, 2560)
	app.Audit()
	app.Stop()

	// Interrupt an upgrade before the first confirmed vector, then roll
	// back without recomputing the existing index.
	replacement := fixtures.Start()
	defer replacement.Close()
	pending := replacement.Embeddings.PauseNext()
	switching := runner.Start(root, replacement.URL)
	defer switching.Stop()
	blocked := awaitRelease(pending)
	check.Expect(switching.JSON("/metrics")["pending_chunks"], 2, "pending upgrade")
	vectors(switching, custom, 2560)
	switching.Stop()
	awaitClosed(blocked)
	restored := runner.Configured(root, replacement.URL, map[string]string{
		"LOOM_EMBEDDING_MODEL": "qwen3-embedding-4b", "LOOM_EMBEDDING_ID": custom,
	})
	defer restored.Stop()
	restored.Wait(2, 10)
	check.Expect(len(replacement.Embeddings.Calls()), 1, "calls after rollback")
	vectors(restored, custom, 2560)
	restored.Audit()
}

func longMetadata(lib *runner.Library, app *runner.Backend, metadata *fixtures.Runtime) {
	// Both a prefix and a head/tail split miss this identifying block.
	// Use more than one full window of distinct paragraphs on each side.
	scan := lib.Doc("bicycle")
	clause := strings.Repeat("General terms and conditions — customer copy. ", 12)
	var clauses strings.Builder
	for letter := 'A'; letter <= 'Z'; letter++ {
		fmt.Fprintf(&clauses, "Clause %c. %s\n\n", letter, clause)
	}
	terms := clauses.String()
	check.That(len(terms) > 12000, "short context fixture")
	dates := "Issue date:\n\n2025-09-17\n\nIssue date:\n\n2026-09-17"
	last := "Issue date: 17 December 2026"
	text := "## Instructions\n\n" + terms + "# Annual pass renewal\nIssuer: Maple Transit\n\n" + dates + "\n\n" + strings.Repeat("x ", 374) + last + "\n\n" + terms + "End."
	lib.Fixtures(Object{scan.Key(): Object{"pages": 1, "markdown": text}})
	defer lib.Fixtures(nil)
	id := app.Upload(scan)
	app.Wait(3, 10)
	check.Expect(app.JSON(fmt.Sprintf("/documents/%d", id))["content"], text, "long transcript")
	calls := metadata.Metadata.Calls()
	check.That(len(calls) > 0, "missing title request")
	excerpt := prompt(calls[len(calls)-1])
	check.That(len(excerpt) <= 12000 && strings.Contains(excerpt, "[…]"), "invalid metadata context length or separator")
	before, after, ok := strings.Cut(excerpt, "Maple Transit")
	check.That(ok && strings.Contains(before, "Annual pass renewal"), "missing title or issuer")
	check.That(strings.Contains(after, dates) && strings.Contains(after, last), "incomplete labeled dates")
	app.Delete(id)
}

func embeddingUpgrade(lib *runner.Library) {
	root := filepath.Join(lib.Root, "embedding-upgrade")
	rt := fixtures.Start()
	defer rt.Close()
	old := runner.Configured(root, rt.URL, map[string]string{"LOOM_EMBEDDING_MODEL": "qwen3-embedding-4b"})
	defer old.Stop()
	hotel := old.Upload(lib.Doc("hotel"))
	old.Upload(lib.Doc("march"))
	old.Wait(2, 10)
	vectors(old, large, 2560)
	before := old.JSON("/metrics")
	old.Stop()

	// Query vectors cannot match old chunks. BM25 must keep working while
	// both replacement jobs are pending.
	first := rt.Embeddings.PauseNext()
	app := runner.Start(root, rt.URL)
	defer app.Stop()
	held := awaitRelease(first)
	vectors(app, large, 2560)
	check.Expect(app.JSON("/metrics")["pending_chunks"], 2, "pending replacements")
	hits := app.Search(semantic("Lisbon"))
	check.Expect(hits["indexed_chunks"], 0, "old chunks must not match a new query vector")
	hit := top(hits, 1, hotel)
	_, marked := snippetRange(app.JSON(fmt.Sprintf("/documents/%d", hotel)), hit)
	check.That(strings.Contains(marked, "Lisbon") && hit["snippet"] == marked, "missing lexical fallback match")
	check.Expect(lastEmbedding(rt), fixtures.Prefix+"lisbon", "query prefix")

	// Persist the first replacement, then crash during the second.
	second := rt.Embeddings.PauseNext()
	held.Resume()
	blocked := awaitRelease(second)
	check.Expect(app.JSON("/metrics")["pending_chunks"], 1, "remaining replacement")
	app.Stop()
	awaitClosed(blocked)
	calls := len(rt.Embeddings.Calls())
	resumed := runner.Start(root, rt.URL)
	defer resumed.Stop()
	resumed.Wait(2, 10)
	vectors(resumed, small, 1024)
	inputs := rt.Embeddings.Calls()
	check.That(calls > 0 && len(inputs) == calls+1 && inputs[calls] == inputs[calls-1], "incorrect resumed embedding jobs")
	after := resumed.JSON("/metrics")
	for _, role := range []string{"ocr", "metadata"} {
		check.Expect(metric(after, role)["count"], metric(before, role)["count"], role+" calls after migration")
	}
	hits = resumed.Search(semantic("lodging"))
	check.Expect(hits["indexed_chunks"], 2, "replaced chunks")
	top(hits, 2, hotel)
	resumed.Audit()
}

func fallbacks(lib *runner.Library) {
	rt, app := lib.Runtime, lib.Backend
	for _, invalid := range []*atomic.Bool{&rt.Embeddings.Fail, &rt.Embeddings.Malformed, &rt.Embeddings.WrongModel, &rt.NullComponent, &rt.Embeddings.DuplicateIndex} {
		before := countMetric(app, "embedding")
		reranks := len(rt.Reranks.Calls())
		invalid.Store(true)
		hits := app.Search(semantic("VIOLET-71"))
		invalid.Store(false)
		top(hits, 1, lib.IDs["bicycle"])
		check.Expect(len(rt.Reranks.Calls()), reranks, "rerank after unavailable embedding")
		check.Expect(countMetric(app, "embedding"), before, "successful embedding count")
	}
	for _, invalid := range []*atomic.Bool{&rt.Reranks.Fail, &rt.Reranks.Malformed, &rt.Reranks.DuplicateIndex} {
		before := countMetric(app, "rerank")
		calls := len(rt.Reranks.Calls())
		invalid.Store(true)
		hits := app.Search(semantic("lodging"))
		invalid.Store(false)
		top(hits, len(lib.Docs), lib.IDs["hotel"])
		check.Expect(len(rt.Reranks.Calls()), calls+1, "rerank calls")
		check.Expect(countMetric(app, "rerank"), before, "successful rerank count")
	}
	log := app.Log()
	for _, role := range []string{"Embedding", "Reranker"} {
		outage := false
		for line := range strings.SplitSeq(log, "\n") {
			if strings.Contains(line, role) && strings.Contains(line, "503") {
				outage = true
				break
			}
		}
		check.That(outage, "missing %s outage status", role)
	}
	check.That(!strings.Contains(log, rt.URL), "provider URL in search logs")
}
