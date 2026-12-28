package fixtures

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/yuxincs/loom/e2e/internal/check"
)

const Prefix = "Instruct: Given a search query, retrieve relevant documents that answer the query\nQuery: "

func terms(text string) map[string]float32 {
	if _, query, found := strings.Cut(text, "\nQuery: "); found {
		text = query
	}
	words := map[string]float32{}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		weight := float32(1)
		switch word {
		case "electricity":
			word = "power"
		case "bike":
			word = "bicycle"
		case "lodging":
			word = "hotel"
		case "a", "an", "and", "at", "for", "in", "is", "my", "of", "on", "the", "to":
			weight = 0.1
		}
		words[word] = weight
	}
	return words
}

// A paused request has two independent signals. Resume lets it finish.
// Done also closes when the backend disconnects before resuming.
type Release struct {
	resume chan struct{}
	Done   <-chan struct{}
	once   sync.Once
}

func newRelease(ctx context.Context) *Release {
	return &Release{resume: make(chan struct{}), Done: ctx.Done()}
}
func (r *Release) Resume() { r.once.Do(func() { close(r.resume) }) }
func (r *Release) wait() {
	select {
	case <-r.Done:
	case <-r.resume:
	}
}

type Model[T any] struct {
	Fail, Malformed, WrongModel atomic.Bool
	DuplicateIndex              atomic.Bool
	mu                          sync.Mutex
	calls                       []T
	gate                        chan *Release
}

// Leave the last index valid. A decoder that silently keeps the last
// duplicate key would then accept this ambiguous reply.
func indexedRows(rows []Object, duplicate bool) any {
	if !duplicate {
		return rows
	}
	encoded := make([]json.RawMessage, len(rows))
	for i, row := range rows {
		encoded[i] = check.JSON(row)
	}
	encoded[0] = append([]byte(`{"index":-1,`), encoded[0][1:]...)
	return encoded
}

func (m *Model[T]) Calls() []T {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

func (m *Model[T]) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}

func (m *Model[T]) PauseNext() <-chan *Release {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gate = make(chan *Release, 1)
	return m.gate
}

func (m *Model[T]) record(ctx context.Context, input T) bool {
	m.mu.Lock()
	m.calls = append(m.calls, input)
	gate := m.gate
	m.gate = nil
	m.mu.Unlock()
	if gate != nil {
		r := newRelease(ctx)
		gate <- r
		r.wait()
	}
	return !m.Fail.Load() && ctx.Err() == nil
}

type ScoredRow struct {
	Title string
	Score float32
}

type ScoredBatch struct {
	Query string
	Rows  []ScoredRow
}

type pause struct {
	pid     int
	release *Release
}

type Runtime struct {
	URL               string
	Embeddings        Model[string]
	NullComponent     atomic.Bool
	Reranks, Metadata Model[Object]
	OCR               Script

	server *httptest.Server
	paused chan pause
	mu     sync.Mutex
	scores []ScoredBatch
}

func (rt *Runtime) Scores() []ScoredBatch {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return slices.Clone(rt.scores)
}

func (rt *Runtime) ResetScores() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.scores = nil
}

func (rt *Runtime) NextOCR() (int, *Release) {
	select {
	case p := <-rt.paused:
		select {
		case <-p.release.Done:
			check.That(false, "OCR ended before release")
		default:
		}
		return p.pid, p.release
	case <-time.After(15 * time.Second):
		check.That(false, "OCR did not start")
	}
	return 0, nil
}

func (rt *Runtime) BlockedOCR(expected int) *Release {
	pid, r := rt.NextOCR()
	check.That(pid == expected, "OCR ran outside invoking backend, got pid %d, expected %d", pid, expected)
	return r
}

func Start() *Runtime {
	rt := &Runtime{paused: make(chan pause, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pause-ocr", rt.pauseOCR)
	mux.HandleFunc("POST /v1/embeddings", provider(rt.embed))
	mux.HandleFunc("POST /v1/rerank", provider(rt.score))
	mux.HandleFunc("POST /v1/chat/completions", provider(rt.chat))
	rt.server = httptest.NewServer(mux)
	rt.URL = rt.server.URL + "/v1"
	return rt
}

func (rt *Runtime) Close() {
	rt.server.CloseClientConnections()
	rt.server.Close()
}

type endpoint func(*http.Request, Object) (Object, int)

func provider(f endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body Object
		if !check.DecodeRequest(r, &body) {
			w.WriteHeader(400)
			return
		}
		output, code := f(r, body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if output != nil {
			_ = json.NewEncoder(w).Encode(output)
		}
	}
}

// ProviderKey gives each isolated role a distinct synthetic credential.
func ProviderKey(role string) string { return "synthetic-" + role }

func authorized(r *http.Request, body Object, defaultModel, role string) bool {
	auth := r.Header.Values("Authorization")
	return body["model"] == defaultModel && len(auth) == 0 || body["model"] == "fixture-"+role && len(auth) == 1 && auth[0] == "Bearer "+ProviderKey(role)
}

// Only the web worker creates these files. Playwright can inspect a job
// mid-flight without guessing the duration of the backend call.
func gate(ctx context.Context, name string) bool {
	if os.Getenv("LOOM_E2E_CLIENT") != "web" {
		return true
	}
	path := filepath.Join(os.Getenv("LOOM_E2E_WORKER"), "hold-"+name)
	timeout := time.After(time.Minute)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-timeout:
			return false
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (rt *Runtime) pauseOCR(w http.ResponseWriter, r *http.Request) {
	var in []any
	if !check.DecodeRequest(r, &in) || len(in) != 2 {
		w.WriteHeader(400)
		return
	}
	pid, ok := in[0].(float64)
	_, thread := in[1].(string)
	if !ok || pid != float64(uint32(pid)) || !thread {
		w.WriteHeader(400)
		return
	}
	if os.Getenv("LOOM_E2E_CLIENT") == "web" {
		if !gate(r.Context(), "ocr") {
			w.WriteHeader(408)
			return
		}
	} else {
		release := newRelease(r.Context())
		select {
		case rt.paused <- pause{int(pid), release}:
			release.wait()
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(nil)
}

func (rt *Runtime) embed(r *http.Request, body Object) (Object, int) {
	alias := "qwen3-embedding-0.6b"
	if body["model"] == "qwen3-embedding-4b" {
		alias = "qwen3-embedding-4b"
	}
	if !authorized(r, body, alias, "embedding") {
		return nil, 401
	}
	input, _ := body["input"].(string)
	if strings.TrimSpace(input) == "" || body["encoding_format"] != "float" {
		return nil, 400
	}
	if !gate(r.Context(), "embedding") {
		return nil, 408
	}
	if !rt.Embeddings.record(r.Context(), input) {
		return nil, 503
	}

	width := 2560
	if body["model"] == "qwen3-embedding-0.6b" {
		width = 1024
	}
	if rt.NullComponent.Load() {
		vector := make([]any, width)
		for i := range vector {
			vector[i] = 1
		}
		vector[width-1] = nil
		return Object{"model": body["model"], "data": []Object{{"index": 0, "embedding": vector}}}, 200
	}
	vector := make([]float32, width)
	words := terms(input)
	for _, word := range slices.Sorted(maps.Keys(words)) {
		digest := sha256.Sum256([]byte(word))
		bucket := binary.BigEndian.Uint32(digest[:4]) % uint32(width)
		vector[bucket] += words[word]
	}
	if len(words) == 0 {
		vector[0] = 1
	}
	if rt.Embeddings.Malformed.Load() {
		vector = vector[:width-1]
	}
	model := body["model"]
	if rt.Embeddings.WrongModel.Load() {
		model = "unrequested-checkpoint"
	}
	rows := []Object{{"object": "embedding", "index": 0, "embedding": vector}}
	return Object{"object": "list", "model": model, "data": indexedRows(rows, rt.Embeddings.DuplicateIndex.Load())}, 200
}

func (rt *Runtime) score(r *http.Request, body Object) (Object, int) {
	if !authorized(r, body, "bge-reranker-v2-m3", "rerank") {
		return nil, 401
	}
	q, ok := body["query"].(string)
	docs, _ := body["documents"].([]any)
	if !ok || len(docs) == 0 || len(docs) > 10 {
		return nil, 400
	}
	if !gate(r.Context(), "matching") {
		return nil, 408
	}
	if !rt.Reranks.record(r.Context(), body) {
		return nil, 503
	}

	var results []Object
	batch := ScoredBatch{Query: q}
	query := terms(q)
	for i, doc := range docs {
		text, ok := doc.(string)
		if !ok {
			return nil, 400
		}
		var overlap float32
		for _, word := range slices.Sorted(maps.Keys(terms(text))) {
			overlap += query[word]
		}
		p := 1 / (1 + float32(math.Exp(float64(6-4*overlap))))
		title, _, _ := strings.Cut(text, "\n")
		batch.Rows = append(batch.Rows, ScoredRow{title, p})
		results = append(results, Object{"index": i, "relevance_score": p})
	}
	rt.mu.Lock()
	rt.scores = append(rt.scores, batch)
	rt.mu.Unlock()
	// Providers sort by score. The backend must map indexes to input rows.
	slices.SortStableFunc(results, func(a, b Object) int {
		av, bv := a["relevance_score"].(float32), b["relevance_score"].(float32)
		if av > bv {
			return -1
		}
		if av < bv {
			return 1
		}
		return 0
	})
	if rt.Reranks.Malformed.Load() {
		results[0]["index"] = 1
		if len(results) > 1 {
			results[0]["index"] = results[1]["index"]
		}
	}
	return Object{"model": body["model"], "results": indexedRows(results, rt.Reranks.DuplicateIndex.Load())}, 200
}

func completion(text, reason string) Object {
	return Object{"choices": []Object{{"index": 0, "finish_reason": reason, "message": Object{"role": "assistant", "content": text}}}}
}

func (rt *Runtime) chat(r *http.Request, body Object) (Object, int) {
	switch body["model"] {
	case "fixture-unavailable":
		return nil, 503
	case "fixture-title":
		if !authorized(r, body, "", "title") {
			return nil, 401
		}
		format, _ := body["response_format"].(Object)
		messages, _ := body["messages"].([]any)
		if format["type"] != "json_schema" || len(messages) < 2 {
			return nil, 400
		}
		system, _ := messages[0].(Object)
		user, _ := messages[1].(Object)
		_, valid := user["content"].(string)
		if system["role"] != "system" || user["role"] != "user" || !valid {
			return nil, 400
		}
		if !rt.Metadata.record(r.Context(), body) {
			return nil, 503
		}
		return completion(`{"title":"Fictional account summary"}`, "stop"), 200
	default:
		if !authorized(r, body, "minicpm-ocr", "ocr") {
			return nil, 401
		}
		return rt.OCR.respond(r.Context(), body)
	}
}
