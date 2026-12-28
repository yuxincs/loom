package regressions

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func flushFiles(app *runner.Backend) {
	db := app.DB()
	defer db.Close()
	runner.Until("finished filename tasks", func() bool {
		return runner.Scalar[int](db, "SELECT NOT EXISTS(SELECT 1 FROM pending_files UNION ALL SELECT 1 FROM pending_file_names)") == 1
	})
}

func namedDownload(app *runner.Backend, id int64, name string) []byte {
	res := app.Do(app.Get(fmt.Sprintf("/documents/%d/file?variant=modified", id)), 200)
	var expected strings.Builder
	expected.WriteString("attachment; filename*=UTF-8''")
	for _, b := range []byte(name) {
		fmt.Fprintf(&expected, "%%%02X", b)
	}
	check.Expect(res.Header.Get("Content-Disposition"), expected.String(), "suggested download name")
	return res.Body
}

func requireAbsent(path string) {
	_, err := os.Lstat(path)
	check.That(os.IsNotExist(err), "unexpected file at %s", path)
}

func filenames(lib *runner.Library) {
	root := filepath.Join(lib.Root, "title-paths")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	dir := filepath.Join(root, "modified")
	taken := filepath.Join(dir, "-East- Q1-Tax-2026.png")
	check.OK(os.WriteFile(taken, []byte("outside Loom"), 0600))
	ledger := lib.Doc("ledger")
	record := correctedFixture(ledger, []Object{{"page": 1, "clockwise": 90, "deskew": 0, "confidence": 0.99}})
	lib.Fixtures(Object{ledger.Key(): record})
	defer lib.Fixtures(nil)
	decomposed := "CAFE\u0301"
	titles := []struct{ key, title string }{
		{"march", "Café.pdf"},
		{"bicycle", decomposed + ".PDF.PDF"},
		{"ledger", "Café"},
		{"january", "../East: Q1\\Tax/2026.png"},
		{"hotel", strings.Repeat("界", 100)},
	}
	ids := make([]int64, len(titles))
	for i, entry := range titles {
		doc := lib.Doc(entry.key)
		doc.Title = entry.title
		ids[i] = app.Upload(doc)
	}
	first, second, third, png, jpeg := ids[0], ids[1], ids[2], ids[3], ids[4]
	app.Wait(5, 15)
	flushFiles(app)
	check.Expect(filepath.Base(app.ModifiedFile(first)), "Café.pdf", "first title")
	check.Expect(filepath.Base(app.ModifiedFile(second)), decomposed+" (2).pdf", "normalized filename collision")
	corrected := app.ModifiedFile(third)
	inode := check.Must(os.Lstat(corrected))
	check.That(filepath.Base(corrected) == "Café (3).pdf" && inode.Mode().IsRegular(), "missing corrected PDF")
	check.Expect(filepath.Base(app.ModifiedFile(png)), "-East- Q1-Tax-2026 (2).png", "reserved filename")
	check.Expect(string(check.Must(os.ReadFile(taken))), "outside Loom", "unmanaged file")
	check.OK(os.Remove(taken))
	bounded := strings.Repeat("界", 80) + ".jpg"
	check.Expect(filepath.Base(app.ModifiedFile(jpeg)), bounded, "bounded title")
	check.That(bytes.Equal(namedDownload(app, jpeg, bounded), lib.Doc("hotel").Bytes), "changed JPEG")
	check.That(bytes.Equal(namedDownload(app, png, "-East- Q1-Tax-2026.png"), lib.Doc("january").Bytes), "changed PNG")
	check.That(bytes.Equal(namedDownload(app, second, decomposed+".pdf"), lib.Doc("bicycle").Bytes), "changed PDF")
	files := make([]string, len(ids))
	for i, id := range ids {
		check.Expect(app.JSON(fmt.Sprintf("/documents/%d", id))["title"], titles[i].title, "unmodified document title")
		files[i] = app.ModifiedFile(id)
		if id != third {
			check.That(check.Must(os.Lstat(files[i])).Mode()&os.ModeSymlink != 0 &&
				bytes.Equal(check.Must(os.ReadFile(files[i])), lib.Doc(titles[i].key).Bytes), "wrong link for document %d", id)
		}
	}
	// Recreate an old ID.ext library while the disposable server is stopped.
	app.Stop()
	for i, file := range files {
		check.OK(os.Rename(file, filepath.Join(dir, fmt.Sprintf("%d%s", ids[i], filepath.Ext(file)))))
	}
	db := recoveryDB(app)
	check.Must(db.Exec(`DROP TRIGGER files_change; DROP TRIGGER files_delete;
		DROP TABLE modified_files; DROP TABLE pending_file_names;`))
	check.OK(db.Close())
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	flushFiles(app)
	check.That(len(check.Must(os.ReadDir(dir))) == 5 && os.SameFile(inode, check.Must(os.Stat(app.ModifiedFile(third)))), "migration rewrote corrected PDF")
	check.Expect(app.ModifiedFile(third), corrected, "migrated filename")
	for i, id := range ids {
		requireAbsent(filepath.Join(dir, fmt.Sprintf("%d%s", id, filepath.Ext(files[i]))))
	}

	// Freeing an earlier name promotes the remaining copies, in ID order.
	app.Delete(first)
	flushFiles(app)
	remaining := app.ModifiedFile(second)
	check.Expect(filepath.Base(remaining), decomposed+".pdf", "promoted filename")
	check.That(bytes.Equal(check.Must(os.ReadFile(remaining)), lib.Doc("bicycle").Bytes), "wrong promoted document")
	promoted := app.ModifiedFile(third)
	check.That(filepath.Base(promoted) == "Café (2).pdf" && os.SameFile(inode, check.Must(os.Stat(promoted))), "changed promoted corrected PDF")
	requireAbsent(corrected)
	doc := fmt.Sprintf("/documents/%d", third)
	app.Send("POST", doc+"/reprocess", nil, 202)
	db = app.DB()
	runner.Until("regenerated title", func() bool {
		return runner.Scalar[int](db, "SELECT count(*) FROM ocr_refresh WHERE document_id=? AND state='applied'", third) == 1
	})
	check.OK(db.Close())
	app.Wait(4, 15)
	flushFiles(app)
	title := check.String(app.JSON(doc)["title"])
	renamed := app.ModifiedFile(third)
	check.That(title != "Café" && filepath.Base(renamed) == title+".pdf", "stale regenerated title")
	requireAbsent(promoted)
	check.That(os.SameFile(inode, check.Must(os.Stat(renamed))), "rename re-encoded PDF")
	check.That(bytes.Equal(namedDownload(app, third, title+".pdf"), check.Must(os.ReadFile(renamed))), "renamed download mismatch")
	lib.Fixtures(nil)
	app.Stop()

	// Interrupt after publication and before acknowledgement. Recovery
	// should remove exactly the claimed path and leave other files intact.
	orphan := filepath.Join(dir, "Interrupted.pdf")
	untouched := filepath.Join(dir, "Unmanaged.pdf")
	check.OK(os.Link(renamed, orphan))
	check.OK(os.WriteFile(untouched, []byte("unmanaged"), 0600))
	db = recoveryDB(app)
	check.Must(db.Exec("INSERT INTO pending_files(document_id) VALUES(?)", third))
	check.Must(db.Exec(`INSERT INTO pending_file_names(document_id,name,name_key,base_key)
		VALUES(?,'Interrupted.pdf','interrupted.pdf','interrupted.pdf')`, third))
	check.OK(db.Close())
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	flushFiles(app)
	requireAbsent(orphan)
	check.Expect(string(check.Must(os.ReadFile(untouched))), "unmanaged", "unmanaged file after recovery")
	check.That(app.ModifiedFile(third) == renamed && os.SameFile(inode, check.Must(os.Stat(renamed))), "lost corrected PDF on restart")
	check.Expect(len(check.Must(os.ReadDir(dir))), 5, "directory entries after recovery")
	app.Audit()
}
