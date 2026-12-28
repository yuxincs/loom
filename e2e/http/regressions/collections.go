package regressions

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func collections(lib *runner.Library) {
	app := lib.Backend
	check.That(len(api.Settled(app)) == 0, "expected empty collection list")
	calls := func() int { return len(lib.Runtime.Reranks.Calls()) }
	before := calls()
	saved := api.Save(app, 0, " Saved ", "  ")
	members(app, saved, nil)
	check.Expect(calls(), before, "manual collection scoring")
	for _, test := range []struct {
		body   Object
		status int
	}{
		{Object{"name": "  "}, 400},
		{Object{"name": strings.Repeat("a", 101)}, 400},
		{Object{"name": "Long", "description": strings.Repeat("a", 1501)}, 400},
		{Object{"name": "saved"}, 409},
	} {
		app.Send("POST", "/collections", test.body, test.status)
	}
	app.Send("PUT", fmt.Sprintf("/collections/%d/documents/9999", saved), nil, 404)
	app.Do(app.Get("/documents?collection=0"), 400)
	january, march, bike, hotel := lib.IDs["january"], lib.IDs["march"], lib.IDs["bicycle"], lib.IDs["hotel"]
	api.SetMember(app, saved, january, true)
	api.SetMember(app, saved, january, true)
	bills := api.Save(app, 0, "Bills", " electricity ")
	travel := api.Save(app, 0, "Travel", "lodging")
	members(app, bills, []int64{january, march})
	members(app, travel, []int64{hotel})
	members(app, saved, []int64{january})
	var memberships []Object
	for _, doc := range check.Rows(app.JSON("/documents?sort=title")["documents"]) {
		memberships = append(memberships, Object{"title": doc["title"], "collections": doc["collection_ids"]})
	}
	snapshot("collections", "memberships", Object{"collections": api.Settled(app), "documents": memberships})
	hits := app.Search(Object{"q": "march", "collection": bills, "semantic": true, "limit": 1})
	check.That(check.Int(hits["total"]) == 2 && check.Int(check.Rows(hits["documents"])[0]["id"]) == march, "collection search filter or ranking")
	check.Expect(app.Search(Object{"q": "Lisbon", "collection": bills})["total"], 0, "collection search excludes other docs")

	// Rule changes may retire automatic matches but must respect explicit
	// inclusions and rejections, including when switching to manual mode.
	api.SetMember(app, bills, january, false)
	api.SetMember(app, bills, bike, true)
	api.Save(app, bills, "Utilities", "invoice")
	members(app, bills, []int64{march, bike})
	api.Save(app, bills, "Trips", "lodging")
	members(app, bills, []int64{bike, hotel})
	api.Save(app, bills, "Trips", "")
	members(app, bills, []int64{bike, hotel})
	api.SetMember(app, bills, hotel, false)
	members(app, bills, []int64{bike})
	collectionRestart(lib)
	importedSections(lib)
}

func collectionRestart(lib *runner.Library) {
	root := filepath.Join(lib.Root, "collections")
	rt := lib.Runtime
	app := runner.Start(root, rt.URL)
	defer app.Stop()
	original := app.Upload(lib.Doc("january"))
	path := fmt.Sprintf("/documents/%d", original)
	app.Wait(1, 30)
	app.Stop()
	// Simulate an older schema where a type used to be searchable.
	db := recoveryDB(app)
	check.Must(db.Exec(`DROP TABLE model_settings;
		ALTER TABLE ocr_refresh_parts DROP COLUMN ocr_model;
		ALTER TABLE documents ADD COLUMN kind TEXT NOT NULL DEFAULT 'OldCategory';
		PRAGMA user_version=3;`))
	check.OK(db.Close())
	app = runner.Start(root, rt.URL)
	defer app.Stop()
	app.Wait(1, 30)
	db = app.DB()
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='document_types'"), 0, "legacy types table")
	check.Expect(app.JSON(settingsPath)["overrides"], Object{}, "default settings after migration")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM pragma_table_info('ocr_refresh_parts') WHERE name='ocr_model'"), 1, "migrated OCR model column")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM pragma_table_info('documents') WHERE name='kind'"), 0, "legacy document kind")
	check.OK(db.Close())
	check.Expect(app.Search(Object{"q": "OldCategory"})["total"], 0, "legacy kind in search")
	check.That(len(api.Settled(app)) == 0, "unexpected legacy collections")
	before := len(rt.Reranks.Calls())
	rt.Reranks.Fail.Store(true)
	defer rt.Reranks.Fail.Store(false)
	bills := api.Save(app, 0, "Bills", "electricity")
	runner.Until("unavailable collection reranker", func() bool { return len(rt.Reranks.Calls()) > before })
	list := check.Rows(app.JSON("/collections")["collections"])
	check.That(check.Int(list[0]["pending"]) == 1 && check.Int(list[0]["count"]) == 0, "lost pending collection match")
	previous := app.JSON(path)
	embeddings := len(rt.Embeddings.Calls())
	app.Stop()
	// Upgrade a populated version 4 library with work still in flight.
	db = recoveryDB(app)
	check.Must(db.Exec(`ALTER TABLE documents ADD COLUMN correspondent TEXT NOT NULL DEFAULT 'LegacySender';
		PRAGMA user_version=4;`))
	check.OK(db.Close())
	rt.Reranks.Fail.Store(false)
	app = runner.Start(root, rt.URL)
	defer app.Stop()
	members(app, bills, []int64{original})
	db = app.DB()
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM pragma_table_info('documents') WHERE name='correspondent'"), 0, "legacy sender column")
	check.OK(db.Close())
	check.Expect(app.Search(Object{"q": "LegacySender"})["total"], 0, "legacy sender in search")
	upgraded := app.JSON(path)
	for _, key := range []string{"id", "title", "date", "content", "page_ranges", "revision", "images"} {
		check.Expect(upgraded[key], previous[key], "migration preserved "+key)
	}
	absent(upgraded, "correspondent")
	check.Expect(len(rt.Embeddings.Calls()), embeddings, "migration reused vectors")

	// A late response must respect a manual removal during inference.
	paused := rt.Reranks.PauseNext()
	meters := api.Save(app, 0, "Meters", "meter")
	release := awaitRelease(paused)
	defer release.Resume()
	matching := app.JSON(path)
	check.That(matching["status"] == "ready" && matching["processing_stage"] == "matching", "missing matching progress")
	api.SetMember(app, meters, original, false)
	release.Resume()
	fresh := app.Upload(lib.Doc("march"))
	app.Wait(2, 30)
	members(app, bills, []int64{original, fresh})
	members(app, meters, []int64{fresh})
	second := fmt.Sprintf("/documents/%d", fresh)
	doc := app.JSON(second)
	check.Expect(doc["collection_ids"], []int64{bills, meters}, "automatic collection IDs")
	absent(doc, "processing_stage")
	url := fmt.Sprintf("/collections/%d", meters)
	app.Send("DELETE", url, nil, 204)
	app.Send("DELETE", url, nil, 404)
	check.Expect(app.JSON(second)["collection_ids"], []int64{bills}, "membership cascade")
	app.Delete(fresh)
	members(app, bills, []int64{original})
	app.Audit()
}

// The only matching term is beyond the ten passages in the first request.
func importedSections(lib *runner.Library) {
	root := filepath.Join(lib.Root, "import-test")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	equipment := api.Save(app, 0, "Equipment", "barometer")
	app.Stop()
	export := filepath.Join(root, "synthetic-import")
	originals := filepath.Join(export, "raw_documents")
	check.OK(os.MkdirAll(originals, 0700))
	ledger := lib.Doc("ledger")
	check.OK(os.WriteFile(filepath.Join(originals, "ledger.pdf"), ledger.Bytes, 0600))
	check.OK(os.WriteFile(filepath.Join(originals, "index.json"), check.JSON([]Object{
		{"id": 42, "path": filepath.Join(originals, "ledger.pdf"), "bytes": len(ledger.Bytes)},
	}), 0600))
	check.OK(os.WriteFile(filepath.Join(export, "metadata.json"), check.JSON(Object{
		"document_types": []Object{{"id": 5, "name": "LegacyType"}},
		"correspondents": []Object{{"id": 7, "name": "Greenhouse Supplies"}},
	}), 0600))
	var body strings.Builder
	for n := 1; n <= 14; n++ {
		fmt.Fprintf(&body, "## Section %d\n\n%s\n\n", n, strings.Repeat("seedling tray ", 80))
	}
	body.WriteString("## Final section\n\nOutdoor barometer")
	check.OK(os.WriteFile(filepath.Join(export, "documents.json"), check.JSON([]Object{
		{"id": 42, "title": "Inventory", "created_date": "2026-03-01", "document_type": 5,
			"correspondent": 7, "content": body.String(), "mime_type": "application/pdf"},
	}), 0600))
	before := len(lib.Runtime.Reranks.Calls())
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(1, 30)
	page := app.JSON("/documents")
	doc := check.Rows(page["documents"])[0]
	id := check.Int(doc["id"])
	// Recover the actual page count without inventing OCR boundaries.
	detail := app.JSON(fmt.Sprintf("/documents/%d", id))
	check.Expect(detail["pages"], 2, "imported page count")
	absent(detail, "path", "correspondent", "type")
	absent(doc, "correspondent", "type")
	check.Expect(detail["page_ranges"], []any{}, "imported page map")
	check.Expect(detail["content"], body.String(), "imported text")
	for _, query := range []string{"Greenhouse Supplies", "LegacyType"} {
		check.Expect(app.Search(Object{"q": query})["total"], 0, "obsolete field in search")
	}
	members(app, equipment, []int64{id})
	chunks := int(check.Int(page["total_chunks"]))
	check.That(chunks > 10, "expected multiple scoring batches")
	calls := lib.Runtime.Reranks.Calls()
	requests := calls[before:]
	check.Expect(len(requests), (chunks+9)/10, "collection scoring batches")
	var inputs []any
	for _, request := range requests {
		inputs = append(inputs, check.Array(request["documents"])...)
	}
	check.That(len(inputs) == chunks && strings.Contains(check.String(inputs[len(inputs)-1]), "barometer"), "missing final imported passage")
	api.Save(app, equipment, "Instruments", "barometer")
	app.Stop()
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(1, 30)
	members(app, equipment, []int64{id})
	check.Expect(len(lib.Runtime.Reranks.Calls()), len(calls), "redundant scoring after rename or reimport")
	app.Audit()
}
