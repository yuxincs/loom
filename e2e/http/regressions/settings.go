package regressions

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/yuxincs/loom/e2e/fixtures"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func reindex(app *runner.Backend, rt *fixtures.Runtime, body Object, id string, dimensions int) Object {
	before := len(rt.Embeddings.Calls())
	saved := saveSettings(app, body)
	embedding := check.Obj(check.Obj(saved["effective"])["embedding"])
	check.Expect(embedding["model_id"], id, "effective embedding identity")
	check.Expect(embedding["dimensions"], dimensions, "effective embedding dimensions")
	// The two documents each have one distinct passage.
	runner.Until("model replacement", func() bool { return len(rt.Embeddings.Calls()) >= before+2 })
	app.Wait(2, 10)
	check.Expect(len(rt.Embeddings.Calls()), before+2, "reindex call count")
	vectors(app, id, dimensions)
	return saved
}

func settings(lib *runner.Library) {
	root := filepath.Join(lib.Root, "model-settings")
	rt := fixtures.Start()
	defer rt.Close()
	env := map[string]string{"LOOM_METADATA_API_KEY": fixtures.ProviderKey("title")}
	initial := runner.Configured(root, rt.URL, env)
	defer initial.Stop()
	defaults := initial.JSON(settingsPath)
	payload := string(check.JSON(defaults))
	check.That(!strings.Contains(payload, fixtures.ProviderKey("title")) && !strings.Contains(payload, rt.URL), "private settings exposed")
	snapshot("settings", "defaults", defaults)

	saveSettings(initial, Object{"metadata": "fixture-title"})
	hotel := initial.Upload(lib.Doc("hotel"))
	initial.Wait(1, 10)
	detail := fmt.Sprintf("/documents/%d", hotel)
	check.Expect(initial.JSON(detail)["title"], "Fictional account summary", "configured title")
	check.Expect(len(rt.Metadata.Calls()), 1, "metadata calls")
	overrides := Object{
		"metadata":  "fixture-title",
		"embedding": Object{"model": "qwen3-embedding-0.6b", "query_prefix": "find: "},
		"rerank":    Object{"model": "", "score": "logit"},
	}
	saved := saveSettings(initial, overrides)
	check.Expect(check.Obj(saved["effective"])["rerank"], overrides["rerank"], "disabled reranker")
	check.Expect(saveSettings(initial, overrides), saved, "idempotent model settings")
	invalidSettings(initial)
	check.Expect(initial.JSON(settingsPath), saved, "invalid update changed active settings")
	db := initial.DB()
	stored := runner.Scalar[string](db, "SELECT overrides FROM model_settings")
	check.OK(db.Close())
	check.Expect(check.Decode[Object]([]byte(stored)), overrides, "stored overrides")
	initial.Stop()

	app := runner.Configured(root, rt.URL, env)
	defer app.Stop()
	check.Expect(app.JSON(settingsPath), saved, "settings after restart")
	app.Wait(1, 10)
	calls := func() int { return len(rt.Embeddings.Calls()) }
	check.Expect(calls(), 1, "query-only changes must preserve the index")

	// Roll back before the first new vector arrives. The next upload waits
	// for the worker to advance past that cancelled request.
	bigger := Object{"embedding": Object{"model": "qwen3-embedding-4b"}}
	pending := rt.Embeddings.PauseNext()
	saveSettings(app, bigger)
	held := awaitRelease(pending)
	check.Expect(app.JSON("/metrics")["pending_chunks"], 1, "pending upgrade")
	vectors(app, small, 1024)
	check.Expect(saveSettings(app, overrides), saved, "embedding rollback")
	awaitClosed(held)
	app.Upload(lib.Doc("march"))
	app.Wait(2, 10)
	vectors(app, small, 1024)
	check.Expect(calls(), 3, "rollback must reuse the original vector")
	query := semantic("Lodging")
	check.Expect(app.Search(query)["total"], 2, "retrieval count")
	check.Expect(len(rt.Reranks.Calls()), 0, "disabled reranker calls")
	check.Expect(lastEmbedding(rt), "find: lodging", "custom query prefix")

	// A late reply from an abandoned model identity cannot consume jobs
	// required by its replacement.
	pending = rt.Embeddings.PauseNext()
	saveSettings(app, Object{"embedding": Object{"model": "qwen3-embedding-4b", "identity": "discarded"}})
	held = awaitRelease(pending)
	before := calls()
	switched := saveSettings(app, bigger)
	held.Resume()
	app.Wait(2, 10)
	vectors(app, large, 2560)
	check.Expect(calls(), before+2, "replacements after abandoned model")
	check.Expect(check.Obj(switched["effective"])["metadata"], "", "reset metadata model")
	check.Expect(app.Search(query)["total"], 2, "reranked result count")
	check.Expect(len(rt.Reranks.Calls()), 1, "restored reranker calls")

	prefixed := Object{"embedding": Object{"model": "qwen3-embedding-4b", "identity": "revision-2", "dimensions": 2560, "passage_prefix": "doc: "}}
	id := "revision-2/prefix-" + fixtures.Hash([]byte("doc: "))
	reindex(app, rt, prefixed, id, 2560)
	inputs := rt.Embeddings.Calls()
	for _, v := range inputs[len(inputs)-2:] {
		check.That(strings.HasPrefix(v, "doc: "), "missing passage prefix")
	}
	check.Expect(reindex(app, rt, Object{}, small, 1024), defaults, "default models restored")
	check.Expect(app.JSON(detail)["title"], "Fictional account summary", "reindex preserved title")

	// Disabled collection matching retains its jobs. Stale results on a
	// different score scale cannot consume them when matching resumes.
	saveSettings(app, Object{"rerank": Object{"model": ""}})
	travel := api.Save(app, 0, "Travel", "lodging")
	rows := check.Rows(app.JSON("/collections")["collections"])
	check.That(len(rows) == 1 && check.Int(rows[0]["pending"]) == 2, "missing collection jobs")
	before = len(rt.Reranks.Calls())
	pending = rt.Reranks.PauseNext()
	saveSettings(app, Object{"rerank": Object{"model": "bge-reranker-v2-m3", "score": "logit"}})
	held = awaitRelease(pending)
	saveSettings(app, Object{})
	awaitClosed(held)
	members(app, travel, []int64{hotel})
	check.Expect(len(rt.Reranks.Calls()), before+2, "resumed matching calls")
	app.Audit()
}

func invalidSettings(app *runner.Backend) {
	for _, bad := range []any{
		[]any{}, Object{"rerank": []string{""}}, Object{"embedding": []any{"alias", 1024}},
		Object{"api_key": "synthetic-key"}, Object{"embedding": Object{"model": "a", "url": "http://127.0.0.1:0"}},
		Object{"ocr": ""}, Object{"metadata": nil}, Object{"metadata": "  "}, Object{"ocr": "a\nb"},
		Object{"metadata": strings.Repeat("é", 257)}, Object{"embedding": Object{}}, Object{"embedding": Object{"model": ""}},
		Object{"embedding": Object{"model": "a", "identity": " "}},
		Object{"metadata": "", "embedding": Object{"model": "a", "dimensions": 0}},
		Object{"embedding": Object{"model": "a", "dimensions": 65537}},
		Object{"embedding": Object{"model": "a", "query_prefix": strings.Repeat("é", 2049)}},
		Object{"embedding": Object{"model": "a", "passage_prefix": strings.Repeat("é", 2049)}},
		Object{"rerank": Object{"score": "probability"}}, Object{"rerank": Object{"model": "", "score": nil}},
		Object{"rerank": Object{"model": "a", "score": "raw"}},
	} {
		rejectSettings(app, bad)
	}
}
