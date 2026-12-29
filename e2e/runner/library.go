package runner

import (
	"bytes"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	_ "modernc.org/sqlite"
)

type Library struct {
	Root    string
	Docs    []fixtures.Document
	IDs     map[string]int64
	Uploads map[string]string
	Backend *Backend
	Runtime *fixtures.Runtime
}

func newLibrary(root, directory string, docs []fixtures.Document, settings map[string]string, prepare func(*Library)) *Library {
	lib := &Library{Root: root, Docs: docs, IDs: make(map[string]int64), Uploads: make(map[string]string), Runtime: fixtures.Start()}
	ready := false
	defer func() {
		if !ready {
			lib.Close()
		}
	}()
	lib.Backend = Configured(filepath.Join(root, directory), lib.Runtime.URL, settings)
	prepare(lib)
	ready = true
	return lib
}

// Start opens an isolated library using this worker's model fixtures.
func (l *Library) Start(directory string) *Backend {
	return Start(filepath.Join(l.Root, directory), l.Runtime.URL)
}

func (l *Library) Close() {
	l.Backend.Stop()
	l.Runtime.Close()
}

// Populate the model replies and picker files only. Each client must perform
// the actual uploads against its own initially empty library.
func ForScenarios(root, directory string, suite *Suite, settings map[string]string) *Library {
	var docs []fixtures.Document
	if len(suite.Sources) == 0 {
		docs = fixtures.Generate()
	} else {
		for _, s := range suite.Sources {
			docs = append(docs, s.Load())
		}
	}
	return newLibrary(root, directory, docs, settings, func(l *Library) {
		uploads := filepath.Join(root, "uploads")
		check.OK(os.MkdirAll(uploads, 0700))
		setup := suite.Scenarios[0]
		check.That(setup.Setup && len(setup.Steps) == len(l.Docs), "incomplete setup")
		for _, s := range setup.Steps {
			file := check.String(s.Input["file"])
			name := fixtures.Stem(file)
			check.That(s.Input["action"] == "upload" && file != name && !strings.ContainsAny(file, `/\`) && l.Uploads[file] == "", "invalid setup upload %q", file)
			l.Uploads[file] = name
			check.OK(os.WriteFile(filepath.Join(uploads, file), l.Doc(name).Bytes, 0600))
		}
		extras := Object{}
		if len(suite.Sources) == 0 {
			scan := fixtures.RotatedScan(l.Doc("january"))
			for _, doc := range l.Docs {
				check.That(!bytes.Equal(doc.Bytes, scan.Bytes), "duplicate scan")
			}
			check.OK(os.WriteFile(filepath.Join(uploads, fixtures.Scan), scan.Bytes, 0600))
			extras[scan.Key()] = scan.Record
		}
		l.Fixtures(extras)
	})
}

// Only HTTP-specific diagnostics may seed an independent library.
func ForRegressions(root string) *Library {
	return newLibrary(root, "regressions", fixtures.Generate(), nil, func(l *Library) {
		l.Fixtures(nil)
		for _, doc := range l.Docs {
			l.IDs[doc.Name] = l.Backend.Upload(doc)
		}
		l.Backend.Wait(len(l.Docs), 30)
	})
}

func (l *Library) Doc(name string) fixtures.Document {
	for _, d := range l.Docs {
		if d.Name == name {
			return d
		}
	}
	check.That(false, "missing fixture %q", name)
	return fixtures.Document{}
}

func (l *Library) Fixtures(extras Object) {
	records := Object{}
	for _, d := range l.Docs {
		records[d.Key()] = d.Record
	}
	maps.Copy(records, extras)
	tmp := filepath.Join(l.Root, "fixtures.new")
	check.OK(os.WriteFile(tmp, check.JSON(records), 0600))
	check.OK(os.Rename(tmp, filepath.Join(l.Root, "fixtures.json")))
}

func (l *Library) VerifyCorpus() {
	b := l.Backend
	b.Wait(len(l.Docs), 30)
	var ids []int64
	for _, d := range check.Rows(b.JSON("/documents?limit=100")["documents"]) {
		ids = append(ids, check.Int(d["id"]))
	}
	slices.Sort(ids)
	check.Expect(ids, slices.Sorted(maps.Values(l.IDs)), "corpus IDs")
	check.Expect(b.JSON("/collections")["collections"], []any{}, "remaining collections")
	check.Expect(b.JSON("/workflows")["workflows"], []any{}, "remaining workflows")
	db := b.DB()
	defer db.Close()
	Until("storage cleanup", func() bool {
		return Scalar[int](db, `SELECT NOT EXISTS (
            SELECT 1 FROM pending_files
            UNION ALL SELECT 1 FROM pending_uploads
            UNION ALL SELECT 1 FROM pending_image_tasks
            UNION ALL SELECT 1 FROM ingest_jobs
            UNION ALL SELECT 1 FROM collection_jobs)`) == 1
	})
	b.Audit()
	for _, dir := range []string{"originals", "modified"} {
		entries := check.Must(os.ReadDir(filepath.Join(b.Root, dir)))
		check.That(len(entries) == len(l.Docs), "unexpected %d files in %s", len(entries), dir)
	}
	for _, seed := range l.Docs {
		path := fmt.Sprintf("/documents/%d", l.IDs[seed.Name])
		d := b.JSON(path)
		check.Expect(d["content"], seed.Record["markdown"], seed.Name+" OCR")
		if ranges, ok := seed.Record["page_ranges"]; ok {
			check.Expect(d["pages"], seed.Record["pages"], seed.Name+" pages")
			check.Expect(d["page_ranges"], ranges, seed.Name+" page boundaries")
		}
		original := b.Do(b.Get(path+"/file?variant=original"), 200)
		check.That(bytes.Equal(original.Body, seed.Bytes), "changed original for %s", seed.Name)
	}
}

// Storage checks use a fresh read-only SQLite connection. Callers close it
// before moving or replacing a disposable database for a recovery scenario.
func (b *Backend) DB() *sql.DB {
	u := url.URL{Scheme: "file", Path: filepath.Join(b.Root, "loom.sqlite"), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	return check.Must(sql.Open("sqlite", u.String()))
}

func Scalar[T any](db *sql.DB, query string, args ...any) T {
	var value T
	check.OK(db.QueryRow(query, args...).Scan(&value))
	return value
}

func (b *Backend) ModifiedFile(id int64) string {
	db := b.DB()
	defer db.Close()
	name := Scalar[string](db, "SELECT name FROM modified_files WHERE document_id=?", id)
	check.That(filepath.IsLocal(name) && filepath.Clean(name) == name && name != ".", "invalid modified file path for %d", id)
	return filepath.Join(b.Root, "modified", name)
}

func (b *Backend) PublishedFile(id int64) string {
	db := b.DB()
	defer db.Close()
	Until("modified file publication", func() bool {
		return Scalar[int](db, "SELECT count(*) FROM pending_files WHERE document_id=?", id) == 0
	})
	return b.ModifiedFile(id)
}

func (b *Backend) Audit() {
	db := b.DB()
	defer db.Close()
	count := func(table string) int { return Scalar[int](db, "SELECT count(*) FROM "+table) }
	for _, table := range []string{"pending_image_tasks", "ingest_jobs", "collection_jobs", "workflow_deliveries", "pragma_foreign_key_check"} {
		check.That(count(table) == 0, "unexpected entries in %s", table)
	}
	check.That(count("document_fingerprints") == count("documents"), "missing document fingerprints")
	rows := check.Must(db.Query("SELECT DISTINCT sha256 FROM document_images"))
	defer rows.Close()
	hashes := map[string]bool{}
	for rows.Next() {
		var hash string
		check.OK(rows.Scan(&hash))
		hashes[hash] = true
	}
	check.OK(rows.Err())
	files := map[string]bool{}
	images := filepath.Join(b.Root, "images")
	dirs, err := os.ReadDir(images)
	if !os.IsNotExist(err) {
		check.OK(err)
	}
	for _, shard := range dirs {
		dir := filepath.Join(images, shard.Name())
		for _, entry := range check.Must(os.ReadDir(dir)) {
			hash := fixtures.Hash(check.Must(os.ReadFile(filepath.Join(dir, entry.Name()))))
			check.That(shard.Name() == hash[:1] && entry.Name() == hash+".png", "bad image path %s/%s", shard.Name(), entry.Name())
			check.That(!files[hash], "duplicate PNG %s", hash)
			files[hash] = true
		}
	}
	check.Expect(files, hashes, "stored PNG hashes")
}
