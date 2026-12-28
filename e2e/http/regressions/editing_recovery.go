package regressions

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Simulate a pre-upgrade working copy and an interruption in publication,
// then combine it with a scan and retire both sources.
func deleteMergeSources(lib *runner.Library, app *runner.Backend, kept, scan Object, firstFile []byte) {
	root := app.Root
	id, imageID := check.Int(kept["id"]), check.Int(scan["id"])
	current := documentBytes(app, kept, "file")
	db := app.DB()
	revision := runner.Scalar[string](db, "SELECT path FROM documents WHERE id=?", id)
	check.OK(db.Close())
	oldPath := filepath.Join(check.Must(filepath.EvalSymlinks(root)), "originals", filepath.Base(revision))
	output := app.PublishedFile(id)
	temp := filepath.Join(root, "modified", fmt.Sprintf(".%d.tmp", id))
	app.Stop()
	check.OK(os.Rename(revision, oldPath))
	check.OK(os.Remove(output))
	check.OK(os.WriteFile(temp, []byte("interrupted"), 0600))
	db = recoveryDB(app)
	check.Must(db.Exec("UPDATE documents SET path=? WHERE id=?", oldPath, id))
	check.OK(db.Close())

	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	doc := app.JSON(fmt.Sprintf("/documents/%d", id))
	check.That(bytes.Equal(documentBytes(app, doc, "file?variant=original"), firstFile), "original after migration")
	check.That(bytes.Equal(documentBytes(app, doc, "file?variant=modified"), current), "corrected PDF after migration")
	requireAbsent(oldPath)
	requireAbsent(temp)
	check.Must(os.Stat(revision))
	output = app.PublishedFile(id)
	scanOutput := app.PublishedFile(imageID)
	check.That(check.Must(os.Lstat(output)).Mode().IsRegular() && isLink(scanOutput), "recovered file types")
	editFiles(app, 6, 1)
	merge := func(deleteSources bool, status int) Object {
		return mergeDocuments(app, "delete-selected", &deleteSources, status, doc, scan)
	}

	// Fail on the second source deletion. Both source retirements, the
	// receipt and the new document must roll back together.
	db = recoveryDB(app)
	defer db.Close()
	check.Must(db.Exec(fmt.Sprintf(`CREATE TRIGGER reject_second_source BEFORE DELETE ON documents
		WHEN OLD.id=%d BEGIN SELECT raise(ABORT,'synthetic fault'); END;`, imageID)))
	merge(true, 500)
	check.Must(db.Exec("DROP TRIGGER reject_second_source"))
	check.Expect(app.JSON("/documents")["total"], 6, "merge rollback")
	check.That(bytes.Equal(documentBytes(app, doc, "file?variant=original"), firstFile), "lost PDF after rollback")
	check.That(bytes.Equal(documentBytes(app, scan, "file?variant=original"), lib.Doc("january").Bytes), "lost scan after rollback")
	editFiles(app, 6, 1)
	merged := merge(true, 201)
	newID := check.Int(merged["id"])
	check.That(newID > id && check.Int(merged["pages"]) == 2, "destructive merge identity and pages")
	check.Expect(api.PageText(merged, 1), api.PageText(doc, 1), "merged document page")
	check.Expect(api.PageText(merged, 2), api.PageText(scan, 1), "merged scan page")
	for _, retired := range []int64{id, imageID} {
		app.Do(app.Get(fmt.Sprintf("/documents/%d", retired)), 404)
		app.Do(app.Get(fmt.Sprintf("/documents/%d/file?variant=original", retired)), 404)
	}
	requireAbsent(revision)
	requireAbsent(scanOutput)
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM modified_files WHERE document_id IN (?,?)", id, imageID), 0, "retired filenames")
	destination := app.PublishedFile(newID)
	check.That(isLink(destination), "new merged output must link to original")
	if destination != output {
		requireAbsent(output)
	}
	newFile := documentBytes(app, merged, "file?variant=original")
	check.That(bytes.HasPrefix(newFile, []byte("%PDF-")) && bytes.Equal(newFile, documentBytes(app, merged, "file?variant=modified")), "merged PDF bytes")
	app.Wait(5, 15)
	images := check.Rows(merged["images"])
	check.That(len(images) >= 2, "merged images lost")
	for _, img := range images {
		path := fmt.Sprintf("images/%d", check.Int(img["id"]))
		check.That(bytes.HasPrefix(documentBytes(app, merged, path), []byte("\x89PNG")), "image lost after source deletion")
	}
	editFiles(app, 5, 0)
	api.Settled(app)
	runner.Until("retired input cleanup", func() bool { return runner.Scalar[int](db, "SELECT count(*) FROM pending_image_tasks") == 0 })
	app.Audit()
	app.Stop()

	// The retry has no remaining sources to look up. The persisted receipt
	// still identifies the merged PDF and binds the destructive flag.
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	check.Expect(merge(true, 200)["id"], newID, "destructive merge replay")
	merge(false, 409)
	saved := runner.Scalar[string](db, "SELECT path FROM documents WHERE id=?", newID)
	modified := app.PublishedFile(newID)
	check.That(isLink(modified) && bytes.Equal(check.Must(os.ReadFile(modified)), newFile), "wrong merged link after restart")
	check.OK(os.Remove(modified))
	check.That(bytes.Equal(documentBytes(app, merged, "file?variant=modified"), newFile) && isLink(modified), "missing automatic link repair")
	// Block unlink. The original must remain owned until cleanup can finish.
	check.OK(os.Remove(modified))
	check.OK(os.Mkdir(modified, 0700))
	app.Delete(newID)
	check.That(bytes.Equal(check.Must(os.ReadFile(saved)), newFile), "original removed despite blocked unlink")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM pending_files WHERE document_id=?", newID), 1, "missing queued cleanup")
	app.Stop()
	check.OK(os.Remove(modified))
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	runner.Until("resumed file retirement", func() bool { return runner.Scalar[int](db, "SELECT count(*) FROM pending_files") == 0 })
	requireAbsent(saved)
	check.That(merge(true, 410) != nil, "missing expired receipt response")
	editFiles(app, 4, 0)
	check.Expect(len(check.Must(os.ReadDir(filepath.Join(root, "modified")))), 4, "remaining modified files")
	runner.Until("merged document cleanup", func() bool { return check.Catch(app.Audit) == nil })
}

func legacyEditing(lib *runner.Library) {
	root := filepath.Join(lib.Root, "editing-legacy")
	export := filepath.Join(root, "synthetic-import")
	originals := filepath.Join(export, "raw_documents")
	check.OK(os.MkdirAll(originals, 0700))
	ledger := lib.Doc("ledger")
	var index, docs []Object
	for i, item := range []struct {
		pages int
		text  string
	}{
		{2, "# Café\n\n<!-- page-break -->"},
		{2, "One\n\nTwo"},
		// The transcript contains three separators but only two sheets exist.
		{3, "First\n<!-- page-break -->\nSecond\n<!-- page-break -->\nThird"},
	} {
		id := i + 1
		path := fmt.Sprintf("raw_documents/%d.pdf", id)
		check.OK(os.WriteFile(filepath.Join(export, path), ledger.Bytes, 0600))
		index = append(index, Object{"id": id, "path": path, "bytes": len(ledger.Bytes)})
		docs = append(docs, Object{"id": id, "title": fmt.Sprintf("Legacy %d", id), "content": item.text, "mime_type": "application/pdf", "page_count": item.pages})
	}
	check.OK(os.WriteFile(filepath.Join(originals, "index.json"), check.JSON(index), 0600))
	check.OK(os.WriteFile(filepath.Join(export, "documents.json"), check.JSON(docs), 0600))
	check.OK(os.WriteFile(filepath.Join(export, "metadata.json"), []byte("{}"), 0600))
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(3, 15)
	complete := app.JSON("/documents/1")
	first := app.PublishedFile(1)
	check.That(first == filepath.Join(root, "modified", "Legacy 1.pdf") && isLink(first), "missing imported title link")
	partial, wrong := app.JSON("/documents/2"), app.JSON("/documents/3")
	editPages(app, wrong, []int{1}, 422)
	check.Expect(app.JSON("/documents/3"), wrong, "physical page mismatch changed document")
	editPages(app, partial, []int{1}, 422)
	check.Expect(app.JSON("/documents/2"), partial, "partial OCR edit changed document")
	editFiles(app, 3, 0)
	app.Stop()

	// An unavailable metadata model must roll back the generated file
	// before the server returns a failure.
	app = runner.Configured(root, lib.Runtime.URL, map[string]string{"LOOM_METADATA_MODEL": "fixture-unavailable"})
	defer app.Stop()
	deleteSources := true
	mergeDocuments(app, "offline", &deleteSources, 503, complete, partial)
	check.Expect(app.JSON("/documents")["total"], 3, "offline merge rollback")
	editPages(app, complete, []int{2, 1}, 503)
	check.Expect(app.JSON("/documents/1"), complete, "offline edit rollback")
	check.That(bytes.Equal(documentBytes(app, complete, "file"), ledger.Bytes), "offline edit changed original")
	editFiles(app, 3, 0)
	app.Stop()
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	moved := editPages(app, complete, []int{2, 1}, 200)
	check.That(api.PageText(moved, 1) == "" && api.PageText(moved, 2) == "# Café" && moved["title"] == "Café", "legacy page break mapping")
	renamed := app.PublishedFile(1)
	check.That(renamed == filepath.Join(root, "modified", "Café.pdf") && check.Must(os.Lstat(renamed)).Mode().IsRegular(), "renamed legacy file")
	requireAbsent(first)
	blank := editPages(app, moved, []int{1}, 200)
	check.That(check.Int(blank["pages"]) == 1 && blank["title"] == "Untitled" && blank["content"] == "", "blank sheet")
	blankFile := app.PublishedFile(1)
	check.Expect(blankFile, filepath.Join(root, "modified", "Untitled.pdf"), "blank sheet filename")
	requireAbsent(renamed)
	check.Expect(blank["page_ranges"], []Object{{"page": 1, "start": 0, "end": 0}}, "blank sheet ranges")
	app.Wait(3, 15)
	deleteSources = false
	combined := mergeDocuments(app, "legacy", &deleteSources, 201, blank, partial)
	check.That(check.Int(combined["pages"]) == 3 && combined["content"] == partial["content"], "partial legacy merge")
	check.Expect(combined["page_ranges"], []any{}, "invented legacy page boundaries")
	app.Wait(4, 15)
	app.Stop()

	// Re-import must still recognize the archived original as already owned.
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	check.Expect(app.JSON("/documents")["total"], 4, "reimport changed document count")
	check.Expect(app.JSON("/documents/1")["revision"], blank["revision"], "reimport changed revision")
	check.That(bytes.Equal(check.Must(os.ReadFile(filepath.Join(originals, "1.pdf"))), ledger.Bytes), "changed external PDF")
	editFiles(app, 4, 1)
	app.Audit()
	imported := app.PublishedFile(2)
	check.Expect(imported, filepath.Join(root, "modified", "Legacy 2.pdf"), "imported title")
	check.That(isLink(imported) && check.Must(os.Stat(imported)).Mode().Perm()&0222 == 0, "archive is writable")
	check.That(check.Must(os.Stat(filepath.Join(originals, "2.pdf"))).Mode().Perm()&0222 != 0, "external source permissions changed")
	app.Delete(1)
	requireAbsent(blankFile)
	check.That(bytes.Equal(check.Must(os.ReadFile(filepath.Join(originals, "1.pdf"))), ledger.Bytes), "removed external PDF")
	editFiles(app, 3, 0)
	app.Stop()
	check.OK(os.Remove(filepath.Join(originals, "2.pdf")))
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	check.Expect(app.JSON("/documents")["total"], 3, "reimport resurrected deleted document")
	app.Do(app.Get("/documents/1"), 404)
	check.That(bytes.Equal(documentBytes(app, partial, "file?variant=original"), ledger.Bytes), "lost archived import after external deletion")
	editFiles(app, 3, 0)
}
