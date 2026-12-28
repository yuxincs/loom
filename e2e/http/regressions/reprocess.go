package regressions

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func reprocessRequest(app *runner.Backend, id int64, revision string, status int) Object {
	path := fmt.Sprintf("/documents/%d/reprocess", id)
	if revision != "" {
		path += "?revision=" + url.QueryEscape(revision)
	}
	response := app.Do(app.Request("POST", path, nil), status)
	if status != 202 {
		return nil
	}
	return response.JSON()
}

func requestOCR(app *runner.Backend, id int64) Object {
	return reprocessRequest(app, id, "", 202)
}

func recognitionCounts(app *runner.Backend, expected int) {
	report := app.JSON("/metrics")
	for _, name := range []string{"ocr", "metadata"} {
		check.Expect(metric(report, name)["count"], expected, name+" count")
	}
}

// Keep the last published document readable while replacement OCR is pending.
func reprocess(lib *runner.Library) {
	root := filepath.Join(lib.Root, "reprocess")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	original := lib.Doc("march")
	id := app.Upload(original)
	app.Wait(1, 15)
	bills := api.Save(app, 0, "Bills", "electricity")
	workshop := api.Save(app, 0, "Repairs", "bike")
	members(app, bills, []int64{id})
	members(app, workshop, nil)
	path := fmt.Sprintf("/documents/%d", id)
	old := app.JSON(path)
	revision := check.String(old["revision"])
	previousImage := firstFigurePath(old)
	check.Expect(old["title"], original.Title, "original title")
	reprocessRequest(app, id+1, "", 404)
	reprocessRequest(app, id, "stale", 409)
	recognitionCounts(app, 1)
	calls := func() int { return len(lib.Runtime.Embeddings.Calls()) }
	initial := calls()
	scan := lib.Doc("bicycle")
	changed := blockedFixture(scan)
	changed["page_corrections"] = []Object{{"page": 1, "clockwise": 90, "deskew": 0, "confidence": 0.99}}
	lib.Fixtures(Object{original.Key(): changed})

	// Simulate a second writer. Requests must coalesce while the lock is
	// held and while OCR is running.
	unlock := lockFixture(check.Must(os.OpenFile(filepath.Join(root, "refresh.lock"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)))
	defer unlock()
	queued := reprocessRequest(app, id, revision, 202)
	check.Expect(requestOCR(app, id), queued, "queued duplicate request")
	unlock()
	release := lib.Runtime.BlockedOCR(app.PID())
	again := requestOCR(app, id)
	pending := maps.Clone(old)
	pending["processing_stage"] = "ocr"
	app.ExpectDetailChange(pending)
	check.Expect(queued, pending, "queued OCR")
	check.Expect(again, pending, "in-flight OCR")
	check.Expect(app.JSON(path), pending, "published data during OCR")
	list := app.Search(Object{"q": "Meter"})
	check.That(check.Int(list["total"]) == 1 && check.Rows(list["documents"])[0]["processing_stage"] == "ocr", "search during reprocess")
	app.Do(app.Get(previousImage), 200)
	check.That(bytes.Equal(app.Do(app.Get(path+"/file"), 200).Body, original.Bytes), "original unavailable during OCR")
	check.Expect(calls(), initial, "embedding calls during OCR")
	recognitionCounts(app, 1)
	lib.Fixtures(nil)
	release.Resume()
	revised := api.WaitForReprocess(app, id)
	app.Wait(1, 15)
	check.Expect(revised["status"], "ready", "reprocessed status")
	absent(revised, "reprocess_failed")
	check.Expect(revised["title"], "Juniper Bicycle Workshop", "reprocessed title")
	check.Expect(revised["content"], changed["markdown"], "reprocessed Markdown")
	check.Expect(revised["page_corrections"], changed["page_corrections"], "reprocessed corrections")
	check.That(revised["revision"] != revision && check.Int(revised["pages"]) == 1, "missing changed revision")
	reprocessRequest(app, id, revision, 409)
	check.That(bytes.Equal(app.Do(app.Get(path+"/file"), 200).Body, original.Bytes), "original changed after OCR")
	app.Do(app.Get(previousImage), 404)
	stamp := firstFigurePath(revised)
	png := fixturePNG(scan)
	check.That(bytes.Equal(app.Do(app.Get(stamp), 200).Body, png), "wrong replacement image")
	check.Expect(app.Search(Object{"q": "Meter"})["total"], 0, "old search result")
	check.Expect(app.Search(Object{"q": "VIOLET"})["total"], 1, "new search result")
	members(app, bills, nil)
	members(app, workshop, []int64{id})
	check.Expect(calls(), initial+1, "new embedding count")
	recognitionCounts(app, 2)

	// Invalid text offsets must preserve the last good title, OCR, crops,
	// corrections, searchable passages and smart collection memberships.
	invalid := maps.Clone(original.Record)
	invalid["page_ranges"] = []Object{{"page": 1, "start": 0, "end": 99999}}
	lib.Fixtures(Object{original.Key(): invalid})
	requestOCR(app, id)
	expected := maps.Clone(revised)
	expected["reprocess_failed"] = true
	failed := api.WaitForReprocess(app, id)
	app.ExpectDetailChange(expected)
	check.Expect(failed, expected, "preserved document after failure")
	check.That(bytes.Equal(app.Do(app.Get(stamp), 200).Body, png), "lost published image on failure")
	check.Expect(app.Search(Object{"q": "VIOLET"})["total"], 1, "search after failed OCR")
	check.Expect(calls(), initial+1, "embedding calls after failure")
	recognitionCounts(app, 2)

	// Kill the worker mid-retry. Restart must resume without a third click
	// or new vectors for identical inputs.
	lib.Fixtures(Object{original.Key(): changed})
	requestOCR(app, id)
	paused := lib.Runtime.BlockedOCR(app.PID())
	app.Stop()
	waitReleaseClosed(paused, 3*time.Second)
	changed["block"] = false
	lib.Fixtures(Object{original.Key(): changed})
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	retried := api.WaitForReprocess(app, id)
	check.That(retried["content"] == revised["content"] && retried["title"] == revised["title"], "retry changed published data")
	check.Expect(retried["status"], "ready", "retry status")
	absent(retried, "reprocess_failed")
	app.Wait(1, 15)
	members(app, workshop, []int64{id})
	check.Expect(calls(), initial+1, "retry embedding count")
	recognitionCounts(app, 3)
	lib.Fixtures(nil)
	partialChange(lib, app)
	failedUpload(lib, app)
	runner.Until("cleanup after reprocessing", func() bool { return check.Catch(app.Audit) == nil })
	fmt.Println("ok   reprocessing, preserved results, restart, vector reuse and failed upload retry")
	app.Stop()
	promoteBulk(lib)
	retrySections(lib)
	rasterFallback(lib)
}

func promoteBulk(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "promote-bulk"), lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	id := uploadArchive(lib, app, 41)
	ordinary, urgent := lib.Doc("march"), lib.Doc("hotel")
	second, third := app.Upload(ordinary), app.Upload(urgent)
	app.Wait(3, 15)
	path := fmt.Sprintf("/documents/%d", id)
	old := app.JSON(path)
	// The real splitter yields 20 + 10 + 11 pages. Only the middle
	// section has the assembled transcript's first heading.
	title := "Birch Creek equipment register"
	texts := []string{"Delivery cover sheet", "# " + title, "# Inventory appendix"}
	stamps := [][]byte{fixtures.Stamp([3]byte{11, 67, 120}), fixtures.Stamp([3]byte{27, 122, 51}), fixtures.Stamp([3]byte{167, 43, 79})}
	waiting := Object{
		ordinary.Key(): Object{"pages": 1, "markdown": "# Routine reading", "block": true},
		urgent.Key():   Object{"pages": 1, "markdown": "# Priority receipt"},
	}
	records := maps.Clone(waiting)
	for i, pages := range []int{20, 10, 11} {
		texts[i] += "\n\n![stamp](" + fixtures.PDFStamp + ")"
		records[fmt.Sprintf("pdf:%d", pages)] = Object{
			"pages": pages, "markdown": texts[i], "block": i == 2,
			"figures": []Object{{"page": 1, "order": 0, "png": fixtures.Integers(stamps[i])}},
		}
	}
	lib.Fixtures(records)
	db := app.DB()
	defer db.Close()
	worker := startRefresh(app.Root, lib.Runtime.URL, "--start")
	defer worker.stop()
	writer, last := lib.Runtime.NextOCR()
	check.That(writer != app.PID() && writer == worker.cmd.Process.Pid, "unexpected refresh writer")
	rows := check.Must(db.Query("SELECT id FROM document_images WHERE document_id=? AND stage_page IS NOT NULL ORDER BY stage_page", id))
	defer rows.Close()
	var staged []int64
	for rows.Next() {
		var imageID int64
		check.OK(rows.Scan(&imageID))
		staged = append(staged, imageID)
	}
	check.OK(rows.Err())
	check.Expect(len(staged), 2, "private crops before promotion")
	check.Expect(app.JSON(path), old, "published document before promotion")
	active := requestOCR(app, id)
	check.Expect(active["processing_stage"], "ocr", "promoted stage")
	for _, field := range []string{"images", "content", "title"} {
		check.Expect(active[field], old[field], "promoted "+field)
	}
	check.Expect(requestOCR(app, third)["processing_stage"], "ocr", "priority stage")
	// Repeating any of the three sections would now fail. At the next
	// gate the prioritized third upload must already have been processed.
	lib.Fixtures(waiting)
	last.Resume()
	ordinaryStarted := lib.Runtime.BlockedOCR(writer)
	lib.Fixtures(nil)
	ordinaryStarted.Resume()
	worker.wait(30 * time.Second)
	expectPublication(db, second, 1)
	revised := api.WaitForReprocess(app, id)
	priority := api.WaitForReprocess(app, third)
	app.Wait(3, 15)
	check.Expect(revised["title"], title, "assembled title")
	check.Expect(revised["content"], strings.Join(texts, "\n\n"), "assembled transcript")
	check.Expect(revised["pages"], 41, "assembled page count")
	absent(revised, "reprocess_failed")
	images := check.Rows(revised["images"])
	check.That(len(images) == 3 && check.Int(images[0]["id"]) == staged[0] && check.Int(images[1]["id"]) == staged[1], "promoted image IDs")
	for i, img := range images {
		check.That(check.Int(img["page"]) == []int64{1, 21, 31}[i] && img["src"] == fixtures.PDFStamp, "promoted image page")
		data := app.Do(app.Get(fmt.Sprintf("%s/images/%d", path, check.Int(img["id"]))), 200).Body
		check.That(bytes.Equal(stamps[i], data), "promoted image bytes")
	}
	check.Expect(priority["title"], "Priority receipt", "prioritized refresh")
	routine := app.JSON(fmt.Sprintf("/documents/%d", second))
	check.That(routine["title"] == ordinary.Title && routine["content"] == "# Routine reading", "routine refresh")
	recognitionCounts(app, 6)
	runner.Until("cleanup after bulk promotion", func() bool { return check.Catch(app.Audit) == nil })
	fmt.Println("ok   bulk request promotion, assembled title, staged images and queue priority")
}

func retrySections(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "retry-sections"), lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	id := uploadArchive(lib, app, 21)
	app.Wait(1, 15)
	path := fmt.Sprintf("/documents/%d", id)
	old := app.JSON(path)
	published := firstFigurePath(old)
	prefix := "Archive cover 🗂\n\n![seal](" + fixtures.PDFStamp + ")"
	png := fixtures.Stamp([3]byte{41, 95, 156})
	// The second section reports a single range for eleven pages.
	lib.Fixtures(Object{
		"pdf:10": Object{"pages": 10, "markdown": prefix, "figures": []Object{{"page": 1, "order": 0, "png": fixtures.Integers(png)}}},
		"pdf:11": Object{"pages": 11, "markdown": "Bad map", "page_ranges": []Object{{"page": 1, "start": 0, "end": 7}}},
	})
	requestOCR(app, id)
	old["reprocess_failed"] = true
	failed := api.WaitForReprocess(app, id)
	app.ExpectDetailChange(old)
	check.Expect(failed, old, "unchanged document with failed tail")
	recognitionCounts(app, 1)
	db := app.DB()
	defer db.Close()
	staged := runner.Scalar[int64](db, `SELECT i.id FROM ocr_refresh_parts p JOIN document_images i USING(document_id)
        WHERE p.document_id=? AND p.start_page=0 AND p.end_page=10 AND i.stage_page=0`, id)
	hidden := fmt.Sprintf("%s/images/%d", path, staged)
	app.Do(app.Get(hidden), 404)
	app.Do(app.Get(published), 200)
	tail := "# Recovered inventory"
	lib.Fixtures(Object{"pdf:10": Object{"pages": 10, "markdown": "Unexpected repeat"}, "pdf:11": Object{"pages": 11, "markdown": tail}})
	requestOCR(app, id)
	done := api.WaitForReprocess(app, id)
	app.Wait(1, 15)
	absent(done, "reprocess_failed")
	check.Expect(done["title"], "Recovered inventory", "retried title")
	check.Expect(done["content"], prefix+"\n\n"+tail, "retained PDF prefix")
	check.Expect(check.Rows(done["page_ranges"])[10]["start"], utf8.RuneCountInString(prefix)+2, "retried offset")
	check.Expect(check.Rows(done["images"])[0]["id"], staged, "retained crop ID")
	check.That(bytes.Equal(app.Do(app.Get(hidden), 200).Body, png), "lost staged image")
	app.Do(app.Get(published), 404)
	recognitionCounts(app, 2)
	runner.Until("retiring replaced images", func() bool { return check.Catch(app.Audit) == nil })
	fmt.Println("ok   manual retry publishes the retained PDF prefix and its private images")
}

func rasterFallback(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "raster-fallback"), lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	doc := lib.Doc("march")
	doc.Bytes = append(slices.Clone(doc.Bytes), '\n')
	lib.Fixtures(Object{doc.Key(): doc.Record})
	id := app.Upload(doc)
	app.Wait(1, 15)
	source := filepath.Join(app.Root, "source.pdf")
	check.OK(os.WriteFile(source, doc.Bytes, 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mutool", "draw", "-q", "-F", "png", "-c", "rgb", "-o", "-", "-b", "CropBox", "-r", "120", "-w", "1667", "-h", "1667", source, "1")
	cmd.Env = append(runner.CleanEnv(), "LC_ALL=C")
	data := check.Must(cmd.Output())
	check.That(bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")), "invalid fixture raster")
	// Only the compact raster has a matching record. Both the PDF and the
	// initial 216 dpi image are rejected by the deterministic worker.
	text := "# Recovered statement\n\nClosing balance 127.63 USD"
	lib.Fixtures(Object{fixtures.Hash(data): Object{"pages": 1, "markdown": text}})
	requestOCR(app, id)
	done := api.WaitForReprocess(app, id)
	app.Wait(1, 15)
	check.That(done["title"] == "Recovered statement" && done["content"] == text, "wrong raster fallback transcript")
	check.Expect(done["page_ranges"], []Object{{"page": 1, "start": 0, "end": utf8.RuneCountInString(text)}}, "raster fallback ranges")
	check.Expect(done["mime"], "application/pdf", "raster fallback MIME")
	absent(done, "reprocess_failed")
	check.That(bytes.Equal(app.Do(app.Get(fmt.Sprintf("/documents/%d/file", id)), 200).Body, doc.Bytes), "changed original PDF on fallback")
	recognitionCounts(app, 2)
	runner.Until("retiring the original stamp", func() bool { return check.Catch(app.Audit) == nil })
	fmt.Println("ok   single-page recovery at 120 dpi preserves the original PDF")
}

func partialChange(lib *runner.Library, app *runner.Backend) {
	ledger := lib.Doc("ledger")
	id := app.Upload(ledger)
	app.Wait(2, 15)
	before := api.WaitForReprocess(app, id)
	check.Expect(app.JSON("/documents")["total_chunks"], 3, "initial passage count")
	// Only the final passage changes. Keep page offsets and row lengths.
	updated := maps.Clone(ledger.Record)
	text := strings.ReplaceAll(check.String(updated["markdown"]), "Rain gauge", "Rain meter")
	updated["markdown"] = text
	lib.Fixtures(Object{ledger.Key(): updated})
	defer lib.Fixtures(nil)
	calls := len(lib.Runtime.Embeddings.Calls())
	requestOCR(app, id)
	after := api.WaitForReprocess(app, id)
	app.Wait(2, 15)
	check.Expect(after["content"], text, "changed passage")
	check.Expect(after["page_ranges"], before["page_ranges"], "unchanged passage boundaries")
	check.Expect(app.JSON("/documents")["total_chunks"], 3, "updated passage count")
	check.Expect(len(lib.Runtime.Embeddings.Calls()), calls+1, "partial replacement vectors")
	recognitionCounts(app, 5)
}

func failedUpload(lib *runner.Library, app *runner.Backend) {
	scan := lib.Doc("january")
	lib.Fixtures(Object{scan.Key(): Object{"pages": 0, "markdown": ""}})
	defer lib.Fixtures(nil)
	id := app.Upload(scan)
	failed := api.WaitForReprocess(app, id)
	check.That(failed["status"] == "failed" && failed["original"] == true, "expected terminal rejection")
	lib.Fixtures(Object{scan.Key(): blockedFixture(scan)})
	pending := requestOCR(app, id)
	release := lib.Runtime.BlockedOCR(app.PID())
	check.That(pending["status"] == "processing" && pending["processing_stage"] == "ocr", "failed scan not queued")
	lib.Fixtures(nil)
	release.Resume()
	current := api.WaitForReprocess(app, id)
	app.Wait(3, 15)
	check.That(check.Int(current["id"]) == id && current["content"] == scan.Record["markdown"], "retry changed scan identity")
	check.Expect(current["status"], "ready", "retried scan status")
	absent(current, "reprocess_failed")
	recognitionCounts(app, 6)
}
