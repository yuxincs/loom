package regressions

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Run a real, independent CLI and join it on every path, including
// assertion failures while the deterministic provider has it paused.
type refreshProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	log  bytes.Buffer
	err  error
}

func startRefresh(root, inference, action string) *refreshProcess {
	cmd := runner.Isolated(runner.Binary(), root, "refresh", action)
	cmd.Env = append(cmd.Env, "LOOM_INFERENCE_URL="+inference)
	p := &refreshProcess{cmd: cmd, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &p.log, &p.log
	check.OK(cmd.Start())
	go func() { p.err = cmd.Wait(); close(p.done) }()
	return p
}

func (p *refreshProcess) stop() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

func (p *refreshProcess) wait(timeout time.Duration) {
	select {
	case <-p.done:
		check.That(p.err == nil, "bulk OCR failed: %v, %s", p.err, p.log.String())
	case <-time.After(timeout):
		check.That(false, "bulk OCR timeout")
	}
}

func bulkRefresh(root, inference, action string) {
	p := startRefresh(root, inference, action)
	defer p.stop()
	p.wait(30 * time.Second)
}

func waitRefreshApplied(app *runner.Backend, n int) {
	runner.Until("applying staged OCR", func() bool {
		report := check.Obj(app.JSON("/metrics")["refresh"])
		check.Expect(report["failed"], 0, "failed refreshes")
		return check.Int(report["applied"]) == int64(n)
	})
}

// Permit scheduling jitter while detecting regressions to a five-second poll.
func expectPublication(db *sql.DB, id int64, pages int) {
	runner.UntilWithin("refresh publication", 3*time.Second, func() bool {
		return runner.Scalar[bool](db, "SELECT state='applied' AND pages=? FROM ocr_refresh WHERE document_id=?", pages, id)
	})
}

func refreshChanges(lib *runner.Library) {
	calls := func() int { return len(lib.Runtime.Embeddings.Calls()) }
	root := filepath.Join(lib.Root, "refresh")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	invoice, ledger := lib.Doc("january"), lib.Doc("ledger")
	id, ledgerID := app.Upload(invoice), app.Upload(ledger)
	app.Wait(2, 30)
	gauges := api.Save(app, 0, "Equipment", "Rain gauge")
	members(app, gauges, []int64{ledgerID})
	invoicePath, path := fmt.Sprintf("/documents/%d", id), fmt.Sprintf("/documents/%d", ledgerID)
	oldURL := firstFigurePath(app.JSON(invoicePath))
	priorCalls := calls()
	previous := check.Int(app.JSON("/documents")["total_chunks"])
	db := app.DB()
	defer db.Close()
	app.Stop()

	// Replace just the invoice's PNG. Shorten the ledger to retire stale
	// chunks. A non-BMP character and a combining mark distinguish scalar
	// offsets from byte offsets, UTF-16 units and grapheme counts.
	updated := check.Decode[Object](check.JSON(invoice.Record))
	replacement := fixtures.Stamp([3]byte{214, 105, 18})
	check.Rows(updated["figures"])[0]["png"] = fixtures.Integers(replacement)
	heading := "# Greenhouse Supply Ledger 🪴 e\u0301"
	text := heading + "\n\nReplaced by inventory DEW-910."
	split, end := utf8.RuneCountInString(heading), utf8.RuneCountInString(text)
	shorter := Object{"pages": 2, "markdown": text, "page_ranges": []Object{
		{"page": 1, "start": 0, "end": split}, {"page": 2, "start": split + 2, "end": end},
	}}
	lib.Fixtures(Object{invoice.Key(): updated, ledger.Key(): shorter})
	bulkRefresh(root, lib.Runtime.URL, "--start")
	check.That(recoveryCount(db, "document_images") == 2 && recoveryCount(db, "pending_image_tasks") == 0, "staged image state")
	check.Expect(recoveryCount(db, "ocr_refresh_parts"), 0, "remaining PDF parts")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM ocr_refresh WHERE state='staged'"), 2, "staged refresh results")
	check.Expect(recoveryCount(db, "document_chunks"), previous, "unpublished chunks")
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	waitRefreshApplied(app, 2)
	app.Wait(2, 30)
	runner.Until("retiring replaced crops", func() bool { return recoveryCount(db, "pending_image_tasks") == 0 })
	check.Expect(calls(), priorCalls+1, "changed input embedding calls")
	check.Expect(app.Search(Object{"q": "DEW-910"})["total"], 1, "refreshed search")
	check.Expect(app.Search(Object{"q": "Rain gauge"})["total"], 0, "retired search")
	members(app, gauges, nil)
	check.That(check.Int(app.JSON("/documents")["total_chunks"]) == 2 && previous > 2, "stale chunks survived")
	app.Do(app.Get(oldURL), 404)
	newURL := firstFigurePath(app.JSON(invoicePath))
	check.That(bytes.Equal(app.Do(app.Get(newURL), 200).Body, replacement), "replacement PNG differs")
	revised := app.JSON(path)
	check.Expect(revised["content"], text, "new content")
	check.Expect(revised["page_ranges"], shorter["page_ranges"], "new boundaries")
	app.Audit()
	app.Stop()

	// A changed page mapping with identical text cannot require new vectors.
	shorter["page_ranges"] = []Object{{"page": 1, "start": 0, "end": 0}, {"page": 2, "start": 0, "end": end}}
	lib.Fixtures(Object{invoice.Key(): updated, ledger.Key(): shorter})
	bulkRefresh(root, lib.Runtime.URL, "--start")
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	waitRefreshApplied(app, 2)
	app.Wait(2, 30)
	check.Expect(calls(), priorCalls+1, "unchanged input embedding calls")
	moved, current := app.JSON(path), app.JSON(invoicePath)
	check.Expect(moved["content"], text, "moved content")
	check.Expect(moved["page_ranges"], shorter["page_ranges"], "moved boundaries")

	// Neither an offset past the end nor skipping a letter can overwrite
	// previously published text.
	lib.Fixtures(Object{
		invoice.Key(): Object{"pages": 1, "markdown": "🧾", "page_ranges": []Object{{"page": 1, "start": 0, "end": 2}}},
		ledger.Key():  Object{"pages": 2, "markdown": "ABC", "page_ranges": []Object{{"page": 1, "start": 0, "end": 1}, {"page": 2, "start": 2, "end": 3}}},
	})
	bulkRefresh(root, lib.Runtime.URL, "--start")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM ocr_refresh WHERE state='failed'"), 2, "failed page mappings")
	check.Expect(app.JSON(path), moved, "ledger after invalid OCR")
	check.Expect(app.JSON(invoicePath), current, "invoice after invalid OCR")
	app.Audit()
	app.Stop()
	lib.Fixtures(nil)

	// Simulate a library indexed by a previous embedding model.
	write := recoveryDB(app)
	defer write.Close()
	check.Must(write.Exec("UPDATE document_chunks SET model='older-version'"))
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	runner.Until("model reconciliation", func() bool { return calls() == priorCalls+3 })
	app.Wait(2, 30)
	app.Audit()
	fmt.Println("ok   staged OCR, stale image and chunk removal, reuse and model changes")
}

func publishDuringRefresh(lib *runner.Library) {
	root := filepath.Join(lib.Root, "live-refresh")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	first, second := lib.Doc("hotel"), lib.Doc("march")
	id, next := app.Upload(first), app.Upload(second)
	left, right := app.Upload(lib.Doc("ledger")), app.Upload(lib.Doc("bicycle"))
	app.Wait(4, 30)
	replacement := "# Hotel invoice revision"
	lib.Fixtures(Object{first.Key(): Object{"pages": 1, "markdown": replacement}, second.Key(): blockedFixture(second)})
	defer lib.Fixtures(nil)
	cli := startRefresh(root, lib.Runtime.URL, "--start")
	defer cli.stop()
	paused := lib.Runtime.BlockedOCR(cli.cmd.Process.Pid)
	db := app.DB()
	defer db.Close()
	// The writer still holds its lock. The post-commit notification must
	// publish the first result without waiting for the second document.
	expectPublication(db, id, 1)
	check.Expect(app.JSON(fmt.Sprintf("/documents/%d", id))["content"], replacement, "live refresh")
	source := func(id int64) Object {
		doc := app.JSON(fmt.Sprintf("/documents/%d", id))
		return Object{"id": id, "revision": doc["revision"]}
	}
	req := app.Request("POST", "/documents/merge", Object{"delete_sources": true, "sources": []Object{source(left), source(right)}})
	req.Header.Set("Idempotency-Key", "during-backfill")
	merged := app.Do(req, 201).JSON()
	check.That(check.Int(merged["pages"]) == 3 && recoveryCount(db, "ocr_refresh") == 2, "merge did not retire queued inputs")
	select {
	case <-cli.done:
		check.That(false, "CLI exited with pending OCR")
	default:
	}
	paused.Resume()
	cli.wait(15 * time.Second)
	expectPublication(db, next, 1)
	app.Wait(3, 30)
	app.Audit()
	fmt.Println("ok   committed refresh is visible while the next document is still processing")
}

func supervisedRefresh(lib *runner.Library) {
	root := filepath.Join(lib.Root, "supervised")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	doc := lib.Doc("hotel")
	id := app.Upload(doc)
	app.Wait(1, 30)
	app.Stop()
	// No server can have observed the initial request. Start the backend
	// while the independent CLI already owns this batch.
	lib.Fixtures(Object{doc.Key(): blockedFixture(doc)})
	defer lib.Fixtures(nil)
	cli := startRefresh(root, lib.Runtime.URL, "--start")
	defer cli.stop()
	paused := lib.Runtime.BlockedOCR(cli.cmd.Process.Pid)
	app = runner.Configured(root, lib.Runtime.URL, map[string]string{"LOOM_RESUME_REFRESH": "1"})
	defer app.Stop()
	path := fmt.Sprintf("/documents/%d", id)
	prior := app.JSON(path)
	check.Expect(prior["content"], doc.Record["markdown"], "content during interrupted CLI")
	db := app.DB()
	defer db.Close()
	check.Expect(runner.Scalar[string](db, "SELECT state FROM ocr_refresh WHERE document_id=?", id), "pending", "live batch state")
	replacement := "# Hotel receipt amendment"
	lib.Fixtures(Object{doc.Key(): Object{"pages": 1, "markdown": replacement}})
	cli.stop()
	expectPublication(db, id, 1)
	waitCancelled(lib, paused)
	app.Wait(1, 30)
	updated := app.JSON(path)
	check.Expect(updated["content"], replacement, "resumed content")
	row := check.Rows(app.Search(Object{"q": "amendment"})["documents"])[0]
	check.That(check.Int(row["id"]) == id && updated["revision"] == prior["revision"], "file revision changed on text update")
	check.That(updated["detail_revision"] != prior["detail_revision"] && row["detail_revision"] == updated["detail_revision"], "stale detail in search")
	app.Audit()
	fmt.Println("ok   restarted backend resumes an interrupted CLI batch automatically")
}

func uploadArchive(lib *runner.Library, app *runner.Backend, pages int) int64 {
	doc := lib.Doc("bicycle")
	page, archive := filepath.Join(app.Root, "page.pdf"), filepath.Join(app.Root, "archive.pdf")
	check.OK(os.WriteFile(page, doc.Bytes, 0600))
	args := []string{"merge", "-o", archive}
	for range pages {
		args = append(args, page)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	check.OK(exec.CommandContext(ctx, "mutool", args...).Run())
	doc.Bytes = check.Must(os.ReadFile(archive))
	doc.Record = maps.Clone(doc.Record)
	doc.Record["pages"] = pages
	lib.Fixtures(Object{doc.Key(): doc.Record})
	return app.Upload(doc)
}

func resumePDF(lib *runner.Library) {
	root := filepath.Join(lib.Root, "resume-pdf")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	id := uploadArchive(lib, app, 21)
	app.Wait(1, 30)
	path := fmt.Sprintf("/documents/%d", id)
	original := app.JSON(path)
	db := app.DB()
	defer db.Close()
	stamps := [][]byte{fixtures.Stamp([3]byte{22, 50, 170}), fixtures.Stamp([3]byte{180, 70, 35})}
	texts := []string{"# First 🧾 section\n\n![stamp](" + fixtures.PDFStamp + ")", "# 第二 section\n\n![stamp](" + fixtures.PDFStamp + ")"}
	turn := func(page int) Object {
		return Object{"page": page, "clockwise": 90, "deskew": -1.25, "confidence": 0.99}
	}
	records := Object{}
	for i, pages := range []int{10, 11} {
		records[fmt.Sprintf("pdf:%d", pages)] = Object{
			"pages": pages, "markdown": texts[i], "block": i == 1, "page_corrections": []Object{turn(pages)},
			"figures": []Object{{"page": 1, "order": 0, "png": fixtures.Integers(stamps[i])}},
		}
	}
	lib.Fixtures(records)
	// Both sections reuse the same logical crop filename. Repeatedly kill
	// the CLI while the second section is paused and inspect the first.
	interrupt := func(action string, inspect func(int64)) int64 {
		worker := startRefresh(root, lib.Runtime.URL, action)
		defer worker.stop()
		paused := lib.Runtime.BlockedOCR(worker.cmd.Process.Pid)
		check.Expect(recoveryCount(db, "ocr_refresh_parts"), 1, "completed PDF sections")
		imageID := runner.Scalar[int64](db, `SELECT i.id FROM ocr_refresh_parts p JOIN document_images i USING(document_id)
            WHERE p.document_id=? AND p.start_page=0 AND p.end_page=10 AND p.markdown=?
            AND i.stage_page=0 AND i.src=?`, id, texts[0], fixtures.PDFStamp)
		check.Expect(app.JSON(path), original, "document during interrupted refresh")
		app.Do(app.Get(fmt.Sprintf("%s/images/%d", path, imageID)), 404)
		inspect(imageID)
		worker.stop()
		waitCancelled(lib, paused)
		return imageID
	}
	previous := interrupt("--start", func(int64) { app.Audit() })
	// A checkpoint predating page maps must be rebuilt.
	write := recoveryDB(app)
	defer write.Close()
	update := check.Must(write.Exec("UPDATE ocr_refresh_parts SET version=5,page_ranges=NULL WHERE document_id=?", id))
	check.Expect(check.Must(update.RowsAffected()), 1, "downgraded OCR section")
	staged := interrupt("--resume", func(imageID int64) { check.That(imageID != previous, "legacy checkpoint reused") })
	// A model change must also invalidate the prefix.
	saveSettings(app, Object{"ocr": "second-ocr"})
	replaced := interrupt("--resume", func(imageID int64) {
		check.That(imageID != staged, "mixed model checkpoint")
		check.Expect(runner.Scalar[string](db, "SELECT ocr_model FROM ocr_refresh_parts WHERE document_id=? AND start_page=0", id), "second-ocr", "checkpoint model")
	})

	check.Obj(records["pdf:10"])["markdown"] = "Unexpected repeat"
	check.Obj(records["pdf:11"])["block"] = false
	lib.Fixtures(records)
	bulkRefresh(root, lib.Runtime.URL, "--resume")
	expectPublication(db, id, 21)
	app.Wait(1, 30)
	after := app.JSON(path)
	check.Expect(after["content"], strings.Join(texts, "\n\n"), "resumed content")
	check.Expect(after["pages"], 21, "resumed pages")
	check.Expect(after["title"], original["title"], "bulk OCR title")
	check.Expect(after["page_corrections"], []Object{turn(10), turn(21)}, "corrections on blank sheets")
	ranges := check.Rows(after["page_ranges"])
	check.Expect(len(ranges), 21, "resumed boundaries")
	split := utf8.RuneCountInString(texts[0])
	last := split + 2 + utf8.RuneCountInString(texts[1])
	for i, r := range ranges {
		page := i + 1
		start, end := last, last
		switch {
		case page == 1:
			start, end = 0, split
		case page <= 10:
			start, end = split, split
		case page == 11:
			start = split + 2
		}
		check.Expect(r, Object{"page": page, "start": start, "end": end}, "resumed page boundary")
	}
	images := check.Rows(after["images"])
	check.That(len(images) == 2 && check.Int(images[0]["id"]) == replaced && check.Int(images[1]["id"]) != replaced, "resumed image IDs")
	for i, image := range images {
		check.That(image["src"] == fixtures.PDFStamp && check.Int(image["page"]) == int64(1+i*10), "wrong resumed image")
		data := app.Do(app.Get(fmt.Sprintf("%s/images/%d", path, check.Int(image["id"]))), 200).Body
		check.That(bytes.Equal(data, stamps[i]), "resumed image bytes changed")
	}
	check.That(recoveryCount(db, "ocr_refresh_parts") == 0 && recoveryCount(db, "document_images") == 2, "leftover staged data")
	runner.Until("retiring pre-refresh stamps", func() bool { return recoveryCount(db, "pending_image_tasks") == 0 })
	app.Audit()
	fmt.Println("ok   interrupted 21-page refresh replaces legacy OCR, reuses current checkpoints and preserves image keys")
}
