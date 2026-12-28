package regressions

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func duplicateUpload(app *runner.Backend, data []byte, title, key string) *http.Request {
	req := app.UploadRequest(fixtures.Document{Name: title + ".pdf", Title: title, Bytes: data})
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	return req
}

func reusedUpload(response runner.Response, id int64, replay bool) Object {
	check.Expect(response.Status, 200, "reused upload status")
	expected := ""
	if replay {
		expected = "true"
	}
	check.Expect(response.Header.Get("Idempotency-Replayed"), expected, "replay header")
	check.That(replay || len(response.Header.Values("Idempotency-Replayed")) == 0, "unexpected replay header")
	doc := response.JSON()
	check.That(check.Int(doc["id"]) == id && doc["upload_duplicate"] == true, "expected upload reuse for %d", id)
	return doc
}

func duplicates(lib *runner.Library) {
	concurrentDuplicates(lib)
	importedDuplicates(lib)
	fmt.Println("ok   upload reuse, current revisions, legacy copies and normalized OCR matches")
}

func concurrentDuplicates(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "duplicate-uploads"), lib.Runtime.URL)
	defer app.Stop()
	ledger := lib.Doc("ledger")
	record := maps.Clone(ledger.Record)
	record["block"] = true
	lib.Fixtures(Object{ledger.Key(): record})
	defer lib.Fixtures(nil)

	// Two names, titles and upload keys arrive before OCR can finish.
	send := func(name string) runner.Response { return app.Do(duplicateUpload(app, ledger.Bytes, name, name), 0) }
	var a, b runner.Response
	var err error
	var wg sync.WaitGroup
	wg.Go(func() { err = check.Catch(func() { a = send("north") }) })
	b = send("south")
	wg.Wait()
	check.OK(err)
	winner, other := "north", "south"
	if a.Status != 201 {
		a, b = b, a
		winner, other = other, winner
	}
	check.That(a.Status == 201 && len(a.Header.Values("Idempotency-Replayed")) == 0, "expected one creation")
	created := a.JSON()
	id := check.Int(created["id"])
	_, marked := created["upload_duplicate"]
	check.That(!marked && created["title"] == winner, "unexpected upload winner")
	release := lib.Runtime.BlockedOCR(app.PID())
	lib.Fixtures(nil)
	for _, response := range []runner.Response{b, app.Do(duplicateUpload(app, ledger.Bytes, "renamed", ""), 200)} {
		doc := reusedUpload(response, id, false)
		check.That(doc["status"] == "processing" && doc["title"] == winner, "unexpected in-flight reuse")
	}
	app.Do(duplicateUpload(app, ledger.Bytes, "changed", other), 409)
	release.Resume()
	app.Wait(1, 15)
	ready := reusedUpload(send(other), id, true)
	check.That(ready["status"] == "ready" && ready["title"] == winner, "unexpected replay")
	check.Expect(ready["duplicate_count"], 0, "duplicate count")
	check.Expect(ready["duplicate_matches"], []Object{}, "duplicate matches")
	check.Expect(len(check.Must(os.ReadDir(filepath.Join(app.Root, "originals")))), 1, "stored originals")
	metrics := check.Rows(app.JSON("/metrics")["metrics"])
	for _, name := range []string{"ocr", "metadata"} {
		i := slices.IndexFunc(metrics, func(m Object) bool { return m["name"] == name })
		check.That(i >= 0 && check.Int(metrics[i]["count"]) == 1, "repeated or missing %s work", name)
	}
	app.Audit()

	// Only the active PDF participates in byte matching after an edit.
	path := fmt.Sprintf("/documents/%d", id)
	edited := app.Send("PUT", path+"/pages", Object{"revision": ready["revision"], "pages": []int{1}}, 200)
	check.That(check.Int(edited["id"]) == id && check.Int(edited["pages"]) == 1, "failed to edit PDF")
	current := app.Do(app.Get(path+"/file"), 200).Body
	check.That(!bytes.Equal(current, ledger.Bytes), "edit retained original bytes")
	reusedUpload(app.Do(duplicateUpload(app, current, "edited", ""), 200), id, false)
	restored := app.Upload(ledger)
	check.That(restored != id, "original bytes still identified as active")
	app.Wait(2, 15)

	// Different bytes with matching OCR remain reviewable as two documents.
	scan := lib.Doc("bicycle")
	lib.Fixtures(Object{scan.Key(): Object{"markdown": check.String(edited["content"]), "pages": 1, "figures": []Object{}}})
	scanned := app.Upload(scan)
	app.Wait(3, 15)
	lib.Fixtures(nil)
	review := app.JSON("/documents?duplicates=true")
	check.That(check.Int(review["total"]) == 2 && check.Int(review["duplicate_total"]) == 2, "wrong review group")
	doc := app.JSON(path)
	matches := check.Rows(doc["duplicate_matches"])
	check.That(check.Int(doc["duplicate_count"]) == 1 && len(matches) == 1 && check.Int(matches[0]["id"]) == scanned && matches[0]["kind"] == "text", "unexpected text match")
	app.Delete(id)
	check.Expect(app.JSON("/documents")["duplicate_total"], 0, "remaining duplicates")
	for _, key := range []string{winner, other} {
		check.Expect(send(key).Status, 410, "receipt after deletion")
	}
	reusedUpload(send("new-key"), restored, false)
	app.Audit()
}

func importedDuplicates(lib *runner.Library) {
	root := filepath.Join(lib.Root, "duplicate-import")
	export := filepath.Join(root, "synthetic-import")
	check.OK(os.MkdirAll(filepath.Join(export, "raw_documents"), 0700))
	long := "Orchard Power service statement for account 72819 covering the March billing cycle with eighty five units of energy consumed"
	variant := strings.ReplaceAll(strings.ToUpper(long), " ", " \n\t ")
	short := "Paid in full " + strings.Repeat("-", 90)
	var files, docs []Object
	for i, item := range []struct{ name, title, mime, text string }{
		{"bicycle", "Archive", "application/pdf", long}, {"march", "Original", "application/pdf", variant},
		{"march", "Backup", "application/pdf", long}, {"ledger", "Two pages", "application/pdf", long},
		{"january", "Short A", "image/png", short}, {"hotel", "Short B", "image/jpeg", short},
	} {
		id := i + 1
		doc := lib.Doc(item.name)
		_, ext, _ := strings.Cut(item.mime, "/")
		path := fmt.Sprintf("raw_documents/%d.%s", id, ext)
		check.OK(os.WriteFile(filepath.Join(export, path), doc.Bytes, 0600))
		files = append(files, Object{"path": path, "id": id, "bytes": len(doc.Bytes)})
		docs = append(docs, Object{"id": id, "title": item.title, "content": item.text, "mime_type": item.mime,
			"page_count": doc.Record["pages"], "created_date": fmt.Sprintf("2026-03-%02d", id)})
	}
	for file, data := range map[string]any{"raw_documents/index.json": files, "documents.json": docs, "metadata.json": Object{}} {
		check.OK(os.WriteFile(filepath.Join(export, file), check.JSON(data), 0600))
	}
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(len(docs), 15)
	list := app.JSON("/documents?duplicates=true&sort=title")
	check.That(check.Int(list["total"]) == 3 && check.Int(list["duplicate_total"]) == 3, "unexpected imported duplicates")
	var matches []Object
	for _, row := range check.Rows(list["documents"]) {
		doc := app.JSON(fmt.Sprintf("/documents/%d", check.Int(row["id"])))
		check.That(check.Int(row["duplicate_count"]) == 2 && check.Int(doc["duplicate_count"]) == 2, "wrong match count")
		matches = append(matches, Object{"title": doc["title"], "matches": doc["duplicate_matches"]})
	}
	// File matches take precedence over text, including when IDs are higher.
	snapshot("duplicates", "matches", matches)
	hidden := app.JSON("/documents?duplicates=true&ids=4,5,6")
	check.That(check.Int(hidden["total"]) == 0 && check.Int(hidden["duplicate_total"]) == 3, "duplicate filter changed total")
	one := app.JSON("/documents?duplicates=true&ids=2&limit=1")
	check.That(check.Int(one["total"]) == 1 && check.Int(check.Rows(one["documents"])[0]["duplicate_count"]) == 2, "filtered duplicate group")
	source := lib.Doc("march")
	prior := app.Do(duplicateUpload(app, source.Bytes, "fresh", "old"), 200)
	check.Expect(reusedUpload(prior, 2, false)["title"], "Original", "imported match")
	check.Expect(len(check.Must(os.ReadDir(filepath.Join(root, "originals")))), len(docs), "imported originals")
	app.Stop()

	// New OCR breaks the artificial text match across restarts.
	bulkRefresh(root, lib.Runtime.URL, "--start")
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	waitRefreshApplied(app, len(docs))
	app.Wait(len(docs), 15)
	list = app.JSON("/documents?duplicates=true")
	check.That(check.Int(list["total"]) == 2 && check.Int(list["duplicate_total"]) == 2, "refresh retained stale duplicates")
	original := app.JSON("/documents/2")
	check.That(check.Int(original["duplicate_count"]) == 1 && check.Rows(original["duplicate_matches"])[0]["kind"] == "file", "wrong remaining match")
	app.Delete(2)
	list = app.JSON("/documents")
	check.That(check.Int(list["total"]) == int64(len(docs)-1) && check.Int(list["duplicate_total"]) == 0, "duplicate count after delete")
	app.Do(duplicateUpload(app, source.Bytes, "fresh", "old"), 410)
	reusedUpload(app.Do(duplicateUpload(app, source.Bytes, "fresh", ""), 200), 3, false)
	app.Audit()
}
