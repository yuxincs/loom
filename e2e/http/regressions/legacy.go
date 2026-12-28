package regressions

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

const legacyFixtureModel = "legacy-fixture-v1"

// Older OCR providers streamed a JSON manifest followed by a MIME part for
// each distinct figure. Use its actual SHA-256, MIME length and PNG bytes.
func legacyIllustration(w http.ResponseWriter, geometryOnly bool) {
	png := fixtures.Stamp([3]byte{0, 101, 81})
	hash := fixtures.Hash(png)
	markdown := "Orchard\n\n![stamp](" + fixtures.StampPath + ")"
	figure := Object{"page": 1, "page_width": 1200, "page_height": 1600, "angle": 0, "bbox": []int{0, 0, 120, 80}}
	if !geometryOnly {
		figure["sha256"], figure["bytes"] = hash, len(png)
	}
	manifest := check.JSON(Object{
		"title": "Orchard", "markdown": markdown, "metadata_ms": 1,
		"page_ranges": []Object{{"page": 1, "start": 0, "end": utf8.RuneCountInString(markdown)}},
		"images":      Object{fixtures.StampPath: figure},
	})
	if geometryOnly {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(manifest)
		return
	}
	w.Header().Set("Content-Type", "multipart/mixed; boundary=loom-test")
	_, _ = fmt.Fprintf(w, "--loom-test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s\r\n", len(manifest), manifest)
	_, _ = fmt.Fprintf(w, "--loom-test\r\nContent-Type: image/png\r\nContent-Length: %d\r\nContent-ID: <%s>\r\n\r\n", len(png), hash)
	_, _ = w.Write(png)
	_, _ = fmt.Fprint(w, "\r\n--loom-test--\r\n")
}

func legacyOCR(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Accept") != "multipart/mixed" {
		w.WriteHeader(406)
		return
	}
	form, err := r.MultipartReader()
	if err != nil {
		w.WriteHeader(400)
		return
	}
	file, err := form.NextPart()
	if err != nil || file.FormName() != "file" {
		w.WriteHeader(400)
		return
	}
	data, err := io.ReadAll(file)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	res := Object{"images": Object{}, "metadata_ms": 1}
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		res["title"], res["markdown"] = "First sheet", "AAA\n\nBBB"
		res["page_ranges"] = []Object{{"page": 1, "start": 0, "end": 3}, {"page": 2, "start": 5, "end": 8}}
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		res["title"], res["markdown"] = "Travel", "Lisbon"
		res["page_ranges"] = []Object{{"page": 1, "start": 0, "end": 6}}
	case bytes.HasPrefix(data, []byte("\x89PNG")):
		legacyIllustration(w, false)
		return
	default:
		w.WriteHeader(415)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(check.JSON(res))
}

func legacyProvider() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/ocr", legacyOCR)
	mux.HandleFunc("POST /geometry/v1/ocr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		legacyIllustration(w, true)
	})
	mux.Handle("/geometry/", http.StripPrefix("/geometry", mux))
	mux.HandleFunc("POST /private-ocr-fixture/v1/ocr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "private-ocr-body", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("POST /private-ocr-stream/v1/ocr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "multipart/mixed; boundary=loom-test")
		_, _ = fmt.Fprint(w, "--loom-test\r\nContent-Disposition: form-data; name=\"private-ocr-field\"\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
	})
	mux.HandleFunc("POST /private-ocr-json/v1/ocr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"title":"private-ocr-value","markdown":}`)
	})
	mux.HandleFunc("POST /private-ocr-range/v1/ocr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"title":"private-ocr-value","markdown":"text","page_ranges":[{"page":1,"start":0,"end":99}]}`)
	})
	mux.HandleFunc("GET /v1/embeddings/model", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(check.JSON(Object{"model_id": legacyFixtureModel, "dimensions": 2}))
	})
	post := func(path string, handler func(Object) Object) {
		mux.HandleFunc("POST /v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			var body Object
			if !check.DecodeRequest(r, &body) {
				w.WriteHeader(400)
				return
			}
			result := handler(body)
			if result == nil {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(check.JSON(result))
		})
	}
	post("title", func(input Object) Object {
		if input["content"] != "BBB\n\nAAA" {
			return nil
		}
		return Object{"title": "Reordered sheets"}
	})
	post("embeddings", func(input Object) Object {
		query, hasQuery := input["query"].(bool)
		_, content := input["content"].(string)
		if !hasQuery || !content {
			return nil
		}
		if query && input["content"] == "null component" {
			return Object{"model_id": legacyFixtureModel, "embedding": []any{1, nil}}
		}
		return Object{"model_id": legacyFixtureModel, "embedding": []int{1, 0}}
	})
	post("rerank", func(input Object) Object {
		docs, _ := input["documents"].([]any)
		_, hasModel := input["model"]
		if len(docs) != 2 || input["query"] != "lodging" || hasModel {
			return nil
		}
		for i, doc := range docs {
			if text, ok := doc.(string); ok && strings.Contains(text, "Lisbon") {
				return Object{"model_id": "fixture-ranker", "results": []Object{{"index": i, "score": 1.5}, {"index": 1 - i, "score": -12}}}
			}
		}
		return nil
	})
	return httptest.NewServer(mux)
}

func legacy(lib *runner.Library) {
	service := legacyProvider()
	defer service.Close()
	root := filepath.Join(lib.Root, "compatibility")
	app := runner.Legacy(root, service.URL, nil)
	defer app.Stop()
	legacySettings(app)
	ledger := app.Upload(lib.Doc("ledger"))
	hotel := app.Upload(lib.Doc("hotel"))
	app.Wait(2, 10)
	// Both vectors are identical. Only the legacy scores put Lisbon first.
	result := app.Search(Object{"q": "lodging", "semantic": true})
	check.That(check.Int(result["total"]) == 2 && check.Int(check.Rows(result["documents"])[0]["id"]) == hotel, "legacy reranker ordering")
	check.Expect(app.Search(semantic("null component"))["total"], 0, "legacy null embedding fallback")
	path := fmt.Sprintf("/documents/%d", ledger)
	first := app.JSON(path)
	check.That(first["title"] == "First sheet" && first["content"] == "AAA\n\nBBB", "legacy OCR")
	edited := app.Send("PUT", path+"/pages", Object{"revision": first["revision"], "pages": []int{2, 1}}, 200)
	check.That(edited["title"] == "Reordered sheets" && edited["content"] == "BBB\n\nAAA", "legacy title after edit")
	app.Wait(2, 10)
	jan := app.Upload(lib.Doc("january"))
	app.Wait(3, 10)
	doc := app.JSON(fmt.Sprintf("/documents/%d", jan))
	png := app.Do(app.Get(firstFigurePath(doc)), 200).Body
	check.That(bytes.Equal(png, fixtures.Stamp([3]byte{0, 101, 81})), "legacy multipart PNG")
	app.Audit()
	app.Stop()
	legacyImageImport(root, service.URL+"/geometry", jan)

	// Transport failures leave the queue pending. A complete malformed
	// response fails only its document and must allow the next job to run.
	for _, test := range []struct {
		path, action, detail string
		interrupted          bool
	}{
		{"private-ocr-fixture", "--start", "503", true},
		{"private-ocr-stream", "--resume", "decode", true},
		{"private-ocr-json", "--resume", "invalid-ocr-json", false},
		{"private-ocr-range", "--retry", "extraction-failed", false},
	} {
		cmd := runner.Isolated(runner.Binary(), root, "refresh", test.action)
		cmd.Env = append(cmd.Env, "LOOM_AI_URL="+service.URL+"/"+test.path)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		check.OK(cmd.Start())
		timer := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
		err := cmd.Wait()
		timer.Stop()
		msg := stderr.String()
		if test.interrupted {
			check.That(err != nil && strings.Contains(msg, "--resume") && strings.Contains(msg, test.detail), "missing legacy refresh diagnostic %q", test.detail)
		} else {
			check.OK(err)
			db := app.DB()
			defer db.Close()
			check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM ocr_refresh WHERE state='failed' AND error=?", test.detail), 3, "reports for malformed legacy OCR")
		}
		check.That(!strings.Contains(msg, service.URL) && !strings.Contains(msg, "private-ocr-"), "legacy URL or body leaked in CLI diagnostics")
	}

	// Use the standard title and embedding endpoints. The embedding role
	// intentionally rejects credentials forwarded from the legacy endpoint.
	provider := fixtures.Start()
	defer provider.Close()
	root = filepath.Join(lib.Root, "mixed")
	settings := map[string]string{"LOOM_INFERENCE_API_KEY": fixtures.ProviderKey("legacy"), "LOOM_EMBEDDING_URL": provider.URL,
		"LOOM_METADATA_URL": provider.URL, "LOOM_METADATA_MODEL": "fixture-title", "LOOM_METADATA_API_KEY": fixtures.ProviderKey("title")}
	paused := provider.Metadata.PauseNext()
	app = runner.Legacy(root, service.URL, settings)
	defer app.Stop()
	id := app.Upload(lib.Doc("hotel"))
	request := awaitRelease(paused)
	app.Stop()
	awaitClosed(request)
	// Recovery must succeed from saved OCR even after its listener vanishes.
	service.Close()
	app = runner.Legacy(root, service.URL, settings)
	defer app.Stop()
	app.Wait(1, 10)
	doc = app.JSON(fmt.Sprintf("/documents/%d", id))
	check.That(doc["title"] == "Fictional account summary" && doc["content"] == "Lisbon", "mixed provider title recovery")
	check.Expect(len(provider.Metadata.Calls()), 2, "metadata attempts")
	check.Expect(len(provider.Embeddings.Calls()), 1, "embedding attempts")
	app.Audit()
}

// Geometry-only exports have no PNG on disk. The CLI must backfill an
// existing image ID once, without changing OCR, file revision or vectors.
func legacyImageImport(root, url string, id int64) {
	app := runner.Legacy(root, url, nil)
	defer app.Stop()
	path := fmt.Sprintf("/documents/%d", id)
	app.Send("POST", path+"/reprocess", nil, 202)
	doc := api.WaitForReprocess(app, id)
	check.That(doc["status"] == "ready" && doc["reprocess_failed"] != true, "geometry-only OCR")
	app.Wait(3, 10)
	figure := check.Rows(doc["images"])[0]
	fallback := scanImage(app.Do(app.Get(firstFigurePath(doc)), 200).Body)
	check.That(fallback.Bounds().Dx() == 120 && fallback.Bounds().Dy() == 80, "geometry-only crop dimensions")
	db := app.DB()
	original := runner.Scalar[string](db, "SELECT path FROM documents WHERE id=?", id)
	vector := runner.Scalar[[]byte](db, "SELECT vector FROM document_chunks WHERE document_id=? AND ordinal=0", id)
	check.That(len(vector) > 0, "missing vector before image import")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM document_images WHERE id=? AND sha256 IS NULL", check.Int(figure["id"])), 1, "expected geometry-only image")
	check.OK(db.Close())
	app.Stop()

	plan, crops := filepath.Join(root, "recovery.jsonl"), filepath.Join(root, "crops")
	dir := filepath.Join(crops, fmt.Sprint(id))
	check.OK(os.MkdirAll(dir, 0700))
	png := fixtures.Stamp([3]byte{94, 32, 71})
	descriptor := Object{"page": 1, "bbox": []int{0, 0, 120, 80}, "page_width": 1200, "page_height": 1600,
		"angle": 0, "polygon": []any{}, "sha256": fixtures.Hash(png), "bytes": len(png)}
	check.OK(os.WriteFile(filepath.Join(dir, "0.json"), check.JSON(descriptor), 0600))
	check.OK(os.WriteFile(filepath.Join(dir, "0.png"), png, 0600))
	run := func(text string) ([]byte, error) {
		body := Object{"id": id, "path": filepath.Base(original), "digest": fixtures.Hash([]byte(text)),
			"pages": Object{"1": []Object{{"index": 0, "image_id": figure["id"], "ref": figure["src"]}}}}
		check.OK(os.WriteFile(plan, check.JSON(body), 0600))
		cmd := runner.Isolated(runner.Binary(), root, "import-images", plan, crops, filepath.Dir(original))
		cmd.Env = append(cmd.Env, "LOOM_AI_URL="+url)
		return cmd.CombinedOutput()
	}
	if _, err := run("stale OCR"); err == nil {
		check.That(false, "accepted a stale image recovery plan")
	}
	for _, added := range []int{1, 0} {
		out, err := run(check.String(doc["content"]))
		check.That(err == nil && strings.Contains(string(out), fmt.Sprintf("attached %d images.", added)), "image import: %v %s", err, out)
	}
	app = runner.Legacy(root, url, nil)
	defer app.Stop()
	recovered := app.JSON(path)
	for _, key := range []string{"content", "revision", "images"} {
		check.Expect(recovered[key], doc[key], "image import preserved "+key)
	}
	check.That(bytes.Equal(app.Do(app.Get(firstFigurePath(doc)), 200).Body, png), "imported PNG changed")
	db = app.DB()
	defer db.Close()
	check.That(bytes.Equal(vector, runner.Scalar[[]byte](db, "SELECT vector FROM document_chunks WHERE document_id=? AND ordinal=0", id)), "image import changed vector")
	app.Audit()
}
