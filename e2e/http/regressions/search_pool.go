package regressions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

type rankOptions struct {
	small, failLast, legacy bool
	pauseLast               chan (<-chan struct{})
}

type poolRanker struct {
	mu       sync.Mutex
	options  rankOptions
	requests [][]int
}

func (p *poolRanker) configure(options rankOptions) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.options = options
}

func (p *poolRanker) take() [][]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	requests := p.requests
	p.requests = nil
	return requests
}

func (p *poolRanker) score(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string
		Documents []string
		Model     json.RawMessage
	}
	if !check.DecodeRequest(r, &body) || body.Query != "volume" || len(body.Documents) == 0 {
		w.WriteHeader(400)
		return
	}
	var numbers []int
	for _, doc := range body.Documents {
		first, _, _ := strings.Cut(doc, "\n")
		suffix, ok := strings.CutPrefix(first, "Volume ")
		n, err := strconv.ParseUint(suffix, 10, 8)
		if !ok || err != nil {
			w.WriteHeader(400)
			return
		}
		numbers = append(numbers, int(n))
	}
	p.mu.Lock()
	p.requests = append(p.requests, numbers)
	opts := p.options
	if numbers[len(numbers)-1] == 50 {
		p.options.pauseLast = nil
	}
	p.mu.Unlock()
	if opts.pauseLast != nil {
		if numbers[0] == 1 {
			// Simulate real provider latency to exercise the shared budget.
			select {
			case <-time.After(350 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		if numbers[len(numbers)-1] == 50 {
			// Stall after sending headers to exercise a body-read timeout.
			w.Header().Set("Content-Type", "application/json")
			if _, err := fmt.Fprint(w, `{"private-rerank-body":`); err != nil {
				return
			}
			if http.NewResponseController(w).Flush() != nil {
				return
			}
			opts.pauseLast <- r.Context().Done()
			<-r.Context().Done()
			return
		}
	}
	if opts.legacy {
		if body.Model != nil || len(numbers) > 10 {
			w.WriteHeader(400)
			return
		}
	} else {
		if string(body.Model) != `"bge-reranker-v2-m3"` {
			w.WriteHeader(400)
			return
		}
		if opts.small && len(numbers) > 10 {
			w.WriteHeader(413)
			return
		}
		if opts.failLast && slices.Contains(numbers, 50) {
			w.WriteHeader(503)
			return
		}
	}
	// Scores compare across requests even though every batch starts at 0.
	var results []Object
	for i := len(numbers) - 1; i >= 0; i-- {
		if opts.legacy {
			results = append(results, Object{"index": i, "score": numbers[i]})
		} else {
			results = append(results, Object{"index": i, "relevance_score": float64(numbers[i]) / 100})
		}
	}
	out := Object{"results": results}
	if opts.legacy {
		out["model_id"] = "fixture/v1"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func volumeTitles(result Object) []string {
	check.Expect(result["total"], 52, "volume search total")
	var titles []string
	for _, d := range check.Rows(result["documents"]) {
		titles = append(titles, check.String(d["title"]))
	}
	return titles
}

func volumes(app *runner.Backend, offset, limit int) []string {
	return volumeTitles(app.Search(Object{"q": "volume", "semantic": true, "offset": offset, "limit": limit}))
}

func searchPool(lib *runner.Library) {
	ranker := &poolRanker{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/rerank", ranker.score)
	service := httptest.NewServer(mux)
	defer service.Close()
	defer service.CloseClientConnections()
	root := filepath.Join(lib.Root, "search-pool")
	app := runner.Configured(root, lib.Runtime.URL, map[string]string{"LOOM_RERANK_URL": service.URL + "/v1"})
	defer app.Stop()

	// Equal embedding word sets keep retrieval in upload order.
	var series, expected []string
	for n := 1; n <= 52; n++ {
		series = append(series, fmt.Sprintf("%02d", n))
	}
	var docs []fixtures.Document
	for n := 1; n <= 52; n++ {
		title := fmt.Sprintf("Volume %02d", n)
		expected = append(expected, title)
		docs = append(docs, fixtures.Document{
			Name: fmt.Sprintf("volume-%d.png", n), Bytes: fixtures.Stamp([3]byte{byte(n), 80, 140}), Title: title,
			Record: Object{"pages": 1, "markdown": title + "\nSeries: " + strings.Join(series, " ")},
		})
	}
	uploadFixtures(lib, app, docs, 30)
	var pool []int
	for i := 1; i <= 50; i++ {
		pool = append(pool, i)
	}
	snapshot("search_pool", "ranges", Object{
		"first": volumes(app, 0, 2), "middle": volumes(app, 20, 2), "boundary": volumes(app, 49, 3),
	})
	check.Expect(ranker.take(), [][]int{pool, pool, pool}, "consistent rerank pools")
	check.Expect(volumes(app, 50, 2), []string{"Volume 51", "Volume 52"}, "unreranked tail")
	check.Expect(len(ranker.take()), 0, "rerank beyond cutoff")

	ranker.configure(rankOptions{failLast: true})
	check.Expect(volumes(app, 0, 52), expected, "reranker outage")
	check.Expect(ranker.take(), [][]int{pool}, "outage must not trigger smaller batches")

	ranker.configure(rankOptions{small: true})
	batches := slices.Collect(slices.Chunk(pool, 10))
	slices.Reverse(expected[:50])
	check.Expect(volumes(app, 0, 52), expected, "provider batch fallback")
	check.Expect(ranker.take(), append([][]int{pool}, batches...), "batch negotiation")
	ranker.configure(rankOptions{small: true, failLast: true})
	slices.Reverse(expected[:50])
	check.Expect(volumes(app, 0, 52), expected, "discard partial scores")
	check.Expect(ranker.take(), batches, "remembered provider limit")

	stallLastBatch(lib, app, ranker, expected[1:])
	log := app.Log()
	check.That(strings.Contains(log, "Provider request timed out") && !strings.Contains(log, "private-rerank-body"), "expected redacted rerank body timeout")
	check.Expect(ranker.take(), batches, "stalled rerank batches")
	app.Audit()
	app.Stop()

	ranker.configure(rankOptions{legacy: true})
	legacy := runner.Legacy(root, service.URL, map[string]string{"LOOM_EMBEDDING_URL": lib.Runtime.URL})
	defer legacy.Stop()
	slices.Reverse(expected[:50])
	check.Expect(volumes(legacy, 0, 52), expected, "legacy reranking")
	check.Expect(ranker.take(), batches, "legacy request limit")
	legacy.Audit()
}

func stallLastBatch(lib *runner.Library, app *runner.Backend, p *poolRanker, expected []string) {
	embed := lib.Runtime.Embeddings.PauseNext()
	arrived := make(chan (<-chan struct{}), 1)
	p.configure(rankOptions{small: true, pauseLast: arrived})
	// Spend 350ms each on embedding and the first rerank batch. No request
	// may reset the 1600ms overall budget. Allow 200ms of local overhead.
	ctx, cancel := context.WithTimeout(context.Background(), 1800*time.Millisecond)
	defer cancel()
	req := app.SearchRequest(Object{"q": "volume", "semantic": true, "offset": 1, "limit": 51}).WithContext(ctx)
	finished := make(chan error, 1)
	go func() {
		finished <- check.Catch(func() {
			r := app.Do(req, 200)
			check.Expect(volumeTitles(r.JSON()), expected, "stalled reranker fallback")
		})
	}()
	select {
	case held := <-embed:
		select {
		case <-time.After(350 * time.Millisecond):
			held.Resume()
		case <-held.Done:
			check.That(false, "embedding cancelled too soon")
		}
	case <-ctx.Done():
		check.That(false, "embedding request did not arrive")
	}
	select {
	case err := <-finished:
		check.OK(err)
	case <-ctx.Done():
		check.That(false, "stalled reranking exceeded the shared search budget")
	}
	select {
	case closed := <-arrived:
		select {
		case <-closed:
		case <-time.After(500 * time.Millisecond):
			check.That(false, "timed-out reranking request remained open")
		}
	case <-ctx.Done():
		check.That(false, "final rerank batch not reached")
	}
}
