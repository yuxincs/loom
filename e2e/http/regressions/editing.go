package regressions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func documentBytes(app *runner.Backend, doc Object, resource string) []byte {
	return app.Do(app.Get(fmt.Sprintf("/documents/%d/%s", check.Int(doc["id"]), resource)), 200).Body
}

func isLink(path string) bool {
	return check.Must(os.Lstat(path)).Mode()&os.ModeSymlink != 0
}

type expectedSheet struct {
	source Object
	page   int
}

// Compare both transcript and independently rendered PDF pages. Two sources
// intentionally use the same Markdown image name for different PNGs.
func verifySheets(app *runner.Backend, doc Object, expected []expectedSheet) {
	check.That(doc["mime"] == "application/pdf" && check.Int(doc["pages"]) == int64(len(expected)), "composed PDF type or page count")
	check.Expect(len(check.Array(doc["page_ranges"])), len(expected), "composed OCR ranges")
	check.That(bytes.HasPrefix(documentBytes(app, doc, "file"), []byte("%PDF-")), "missing PDF signature")
	images := check.Rows(doc["images"])
	count := 0
	for i, s := range expected {
		to := i + 1
		check.Expect(api.PageText(doc, to), api.PageText(s.source, s.page), fmt.Sprintf("OCR page %d", to))
		preview := func(page int) string { return fmt.Sprintf("thumbnail?page=%d&width=192", page) }
		rendered := documentBytes(app, doc, preview(to))
		if s.source["mime"] == "application/pdf" {
			check.That(bytes.Equal(rendered, documentBytes(app, s.source, preview(s.page))), "wrong PDF page %d", to)
		} else {
			scanImage(rendered)
		}
		for _, original := range check.Rows(s.source["images"]) {
			if check.Int(original["page"]) != int64(s.page) {
				continue
			}
			check.That(count < len(images), "lost crop on page %d", to)
			crop := images[count]
			check.That(check.Int(crop["page"]) == int64(to) && crop["src"] == original["src"], "wrong crop on page %d", to)
			path := func(img Object) string { return fmt.Sprintf("images/%d", check.Int(img["id"])) }
			check.That(bytes.Equal(documentBytes(app, doc, path(crop)), documentBytes(app, s.source, path(original))), "wrong image bytes on page %d", to)
			count++
		}
	}
	check.Expect(len(images), count, "retained images after removal")
}

type editIndex struct {
	inputs map[string]bool
	calls  int
}

func captureEditIndex(app *runner.Backend, lib *runner.Library) editIndex {
	db := app.DB()
	defer db.Close()
	stale := runner.Scalar[bool](db, `SELECT EXISTS(SELECT 1 FROM previous_chunks) OR EXISTS(
		SELECT 1 FROM document_chunks c JOIN documents d ON d.id=c.document_id
		WHERE substr(d.title||char(10)||d.content,c.start_char+1,c.end_char-c.start_char)<>c.text)`)
	check.That(!stale, "stale passages after PDF edit")
	rows := check.Must(db.Query("SELECT context||text FROM document_chunks WHERE vector IS NOT NULL"))
	defer rows.Close()
	inputs := map[string]bool{}
	for rows.Next() {
		var text string
		check.OK(rows.Scan(&text))
		inputs[text] = true
	}
	check.OK(rows.Err())
	return editIndex{inputs, len(lib.Runtime.Embeddings.Calls())}
}

// Check that the provider saw exactly the newly introduced passage inputs.
func (index *editIndex) verify(app *runner.Backend, lib *runner.Library) int {
	app.Wait(len(lib.Docs)+1, 15)
	after := captureEditIndex(app, lib)
	var expected []string
	for input := range after.inputs {
		if !index.inputs[input] {
			expected = append(expected, input)
		}
	}
	actual := lib.Runtime.Embeddings.Calls()[index.calls:]
	slices.Sort(actual)
	slices.Sort(expected)
	check.That(slices.Equal(actual, expected), "redundant or missing passage embeddings, got %d calls for %d new inputs", len(actual), len(expected))
	*index = after
	return len(actual)
}

func mergeDocuments(app *runner.Backend, key string, deleteSources *bool, status int, docs ...Object) Object {
	sources := make([]Object, len(docs))
	for i, doc := range docs {
		sources[i] = Object{"id": doc["id"], "revision": doc["revision"]}
	}
	body := Object{"sources": sources}
	if deleteSources != nil {
		body["delete_sources"] = *deleteSources
	}
	req := app.Request("POST", "/documents/merge", body)
	req.Header.Set("Idempotency-Key", key)
	return app.Do(req, status).JSON()
}

func editPages(app *runner.Backend, doc Object, order []int, status int) Object {
	return app.Send("PUT", fmt.Sprintf("/documents/%d/pages", check.Int(doc["id"])), Object{"revision": doc["revision"], "pages": order}, status)
}

func editing(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "editing"), lib.Runtime.URL)
	defer app.Stop()
	// A combining character and supplementary code point detect offsets
	// accidentally measured in bytes or UTF-16 code units.
	bike := lib.Doc("bicycle")
	record := maps.Clone(bike.Record)
	record["markdown"] = check.String(record["markdown"]) + "\n\nCafe\u0301 🚲"
	lib.Fixtures(Object{bike.Key(): record})
	defer lib.Fixtures(nil)
	var ids []int64
	for _, doc := range lib.Docs {
		ids = append(ids, app.Upload(doc))
	}
	app.Wait(len(ids), 15)
	lib.Fixtures(nil)
	bills := api.Save(app, 0, "Bills", "electricity")
	members(app, bills, ids[:2])
	var originals []Object
	for _, id := range ids {
		originals = append(originals, app.JSON(fmt.Sprintf("/documents/%d", id)))
	}
	check.Expect(len(originals), 5, "editing corpus")
	january, march, bicycle, hotel, ledger := originals[0], originals[1], originals[2], originals[3], originals[4]
	sources := []Object{bicycle, march, ledger, january, hotel}
	// A malformed or repeated precondition must not bypass revision checks.
	for _, endpoint := range []string{"file", "thumbnail", "reprocess"} {
		method := "GET"
		if endpoint == "reprocess" {
			method = "POST"
		}
		for _, query := range []string{"revision=%zz", "revision=" + check.String(bicycle["revision"]) + "&revision=stale"} {
			path := fmt.Sprintf("/documents/%d/%s?%s", check.Int(bicycle["id"]), endpoint, query)
			app.Do(app.Request(method, path, nil), 400)
		}
	}
	for _, flag := range []string{`"delete_sources":false,"delete_sources":true`, `"delete_sources":null`} {
		raw := json.RawMessage(fmt.Sprintf(`{"sources":%s,%s}`, check.JSON(sources), flag))
		req := app.Request("POST", "/documents/merge", raw)
		req.Header.Set("Idempotency-Key", "invalid-merge")
		app.Do(req, 400)
	}
	mergeDocuments(app, "single", nil, 400, bicycle)
	mergeDocuments(app, "duplicate", nil, 400, march, march)
	index := captureEditIndex(app, lib)
	merged := mergeDocuments(app, "combined", nil, 201, sources...)
	id := check.Int(merged["id"])
	firstFile := documentBytes(app, merged, "file")
	mergedOutput := app.PublishedFile(id)
	check.That(isLink(mergedOutput) && bytes.Equal(check.Must(os.ReadFile(mergedOutput)), firstFile), "initial merged output must link to original")
	check.That(!slices.Contains(ids, id) && merged["revision"] != nil, "merge identity")
	check.That(index.verify(app, lib) > 0, "no merged passages embedded")
	members(app, bills, []int64{ids[0], ids[1], id})
	verifySheets(app, merged, []expectedSheet{{bicycle, 1}, {march, 1}, {ledger, 1}, {ledger, 2}, {january, 1}, {hotel, 1}})
	replay := mergeDocuments(app, "combined", nil, 200, sources...)
	// Mixed-case extensions cannot opt a client into destructive merging.
	alias := app.Request("POST", "/documents/merge", Object{"sources": sources, "DELETE_SOURCES": true})
	alias.Header.Set("Idempotency-Key", "combined")
	check.Expect(app.Do(alias, 200).JSON()["id"], id, "non-destructive replay")
	check.That(check.Int(replay["id"]) == id && replay["revision"] == merged["revision"], "merge replay")
	mergeDocuments(app, "combined", nil, 409, march, bicycle)

	manual := api.Save(app, 0, "Receipts", "")
	api.SetMember(app, manual, id, true)
	for _, order := range [][]int{{}, {1, 1}, {0}, {7}} {
		editPages(app, merged, order, 400)
	}
	unchanged := editPages(app, merged, []int{1, 2, 3, 4, 5, 6}, 200)
	check.Expect(unchanged["revision"], merged["revision"], "identity page order")
	moved := editPages(app, merged, []int{2, 1, 4, 3, 6, 5}, 200)
	check.That(check.Int(moved["id"]) == id && moved["revision"] != merged["revision"], "missing edited revision")
	movedOutput := app.PublishedFile(id)
	check.Expect(movedOutput, filepath.Join(app.Root, "modified", "Orchard Power Invoice.pdf"), "edited PDF title")
	check.That(check.Must(os.Lstat(movedOutput)).Mode().IsRegular() &&
		bytes.Equal(check.Must(os.ReadFile(movedOutput)), documentBytes(app, moved, "file?variant=modified")), "edited output bytes")
	requireAbsent(mergedOutput)
	index.verify(app, lib)
	verifySheets(app, moved, []expectedSheet{{march, 1}, {bicycle, 1}, {ledger, 2}, {ledger, 1}, {hotel, 1}, {january, 1}})
	editPages(app, merged, []int{2}, 409)
	mergeDocuments(app, "stale", nil, 409, merged, march)

	kept := editPages(app, moved, []int{2}, 200)
	check.That(check.Int(kept["id"]) == id && kept["revision"] != moved["revision"], "page removal revision")
	check.Expect(kept["content"], bicycle["content"], "retained OCR")
	check.Expect(index.verify(app, lib), 0, "re-embedded previously indexed page")
	verifySheets(app, kept, []expectedSheet{{bicycle, 1}})
	check.Expect(check.Rows(kept["images"])[0]["id"], check.Rows(merged["images"])[0]["id"], "retained image ID")
	for _, resource := range []string{"thumbnail", "file"} {
		app.Do(app.Get(fmt.Sprintf("/documents/%d/%s?revision=%s", id, resource, check.String(moved["revision"]))), 409)
	}
	check.That(bytes.Equal(api.RevisionBytes(app, kept, "file"), documentBytes(app, kept, "file")), "mismatched revision bytes")
	db := app.DB()
	original := runner.Scalar[string](db, "SELECT original_path FROM edited_documents WHERE document_id=?", id)
	check.OK(db.Close())
	check.That(check.Must(os.Stat(original)).Mode().Perm()&0222 == 0 && bytes.Equal(check.Must(os.ReadFile(original)), firstFile), "original PDF changed")
	check.That(kept["modified"] == true && moved["modified"] == true, "edited document flag")
	absent(merged, "modified")
	check.That(bytes.Equal(documentBytes(app, kept, "file?variant=original"), firstFile), "wrong original after edits")
	current := documentBytes(app, kept, "file?variant=modified")
	check.That(!bytes.Equal(current, firstFile) && bytes.Equal(current, documentBytes(app, kept, "file")), "reader file after edits")
	output := app.PublishedFile(id)
	requireAbsent(movedOutput)
	check.That(check.Must(os.Lstat(output)).Mode().IsRegular() && bytes.Equal(check.Must(os.ReadFile(output)), current), "wrong working copy")
	editFiles(app, len(ids)+1, 1)
	members(app, manual, []int64{id})
	members(app, bills, ids[:2])
	check.Expect(app.Search(Object{"q": "Orchard", "ids": strconv.FormatInt(id, 10)})["total"], 0, "removed page remained searchable")
	for i, source := range originals {
		expected := maps.Clone(source)
		if source["id"] == bicycle["id"] {
			// Keeping just this page creates a text match without changing
			// the original PDF revision or bytes.
			expected["duplicate_count"] = 1
			expected["duplicate_matches"] = []Object{{"id": id, "title": kept["title"], "date": kept["date"], "kind": "text"}}
			check.Expect(check.Rows(kept["duplicate_matches"])[0]["id"], source["id"], "reverse text match")
			app.ExpectDetailChange(expected)
		}
		check.Expect(app.JSON(fmt.Sprintf("/documents/%d", ids[i])), expected, "unchanged merge source")
		check.That(bytes.Equal(documentBytes(app, source, "file"), lib.Docs[i].Bytes), "changed merge source bytes")
	}
	samples := map[string]any{}
	for _, metric := range check.Rows(app.JSON("/metrics")["metrics"]) {
		samples[check.String(metric["name"])] = metric["count"]
	}
	check.Expect(samples["ocr"], len(ids), "unexpected OCR after editing")
	check.Expect(samples["metadata"], len(ids)+3, "metadata generations after editing")
	var results []Object
	for _, doc := range []Object{merged, moved, kept} {
		var imagePages []any
		for _, figure := range check.Rows(doc["images"]) {
			imagePages = append(imagePages, figure["page"])
		}
		results = append(results, Object{"title": doc["title"], "pages": doc["pages"], "image_pages": imagePages})
	}
	snapshot("editing", "pdf_edits", results)
	app.Audit()
	deleteMergeSources(lib, app, kept, january, firstFile)
	legacyEditing(lib)
}

func editFiles(app *runner.Backend, expected, revisions int) {
	check.Expect(len(check.Must(os.ReadDir(filepath.Join(app.Root, "originals")))), expected, "original files")
	check.Expect(len(check.Must(os.ReadDir(filepath.Join(app.Root, "revisions")))), revisions, "working copies")
	db := app.DB()
	defer db.Close()
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM pending_uploads"), 0, "pending PDF uploads")
}
