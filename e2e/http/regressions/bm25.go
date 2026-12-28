package regressions

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func rankedIDs(app *runner.Backend, query string, semantic bool) []int64 {
	row := app.Search(Object{"q": query, "semantic": semantic})
	ids := []int64{}
	for _, doc := range check.Rows(row["documents"]) {
		ids = append(ids, check.Int(doc["id"]))
	}
	check.Expect(row["total"], len(ids), "search total")
	return ids
}

func uploadFixtures(lib *runner.Library, app *runner.Backend, docs []fixtures.Document, timeout int) []int64 {
	records := Object{}
	for _, d := range docs {
		records[d.Key()] = d.Record
	}
	lib.Fixtures(records)
	defer lib.Fixtures(nil)
	var ids []int64
	for _, d := range docs {
		ids = append(ids, app.Upload(d))
	}
	app.Wait(len(ids), timeout)
	return ids
}

func repeatedPassage(lib *runner.Library, app *runner.Backend, count int) {
	// Identical visible previews must point to the correct OCR offsets.
	// Only the second includes the synonym for bike beyond the preview.
	prefix := strings.Repeat("🪴 grove ", 10)
	paragraph := prefix + "lavender " + strings.Repeat("green ", 140)
	first := paragraph + "archive क\n\n"
	body := first + paragraph + "bicycle Café"
	doc := fixtures.Document{Name: "terrace.png", Bytes: fixtures.Stamp([3]byte{190, 62, 14}), Title: "Terrace 🪴", Record: Object{"pages": 1, "markdown": body}}
	lib.Fixtures(Object{doc.Key(): doc.Record})
	id := app.Upload(doc)
	app.Wait(count+1, 15)
	lib.Fixtures(nil)
	detail := app.JSON(fmt.Sprintf("/documents/%d", id))
	check.Expect(detail["content"], body, "repeated passage transcript")
	start := utf8.RuneCountInString(prefix) - 55
	preview := string([]rune(body)[start : start+220])
	check.Expect(strings.Count(body, preview), 2, "matching preview count")
	ids := strconv.FormatInt(id, 10)
	for _, semantic := range []bool{false, true} {
		offset := start
		if semantic {
			offset += utf8.RuneCountInString(first)
		}
		hit := top(app.Search(Object{"q": "lavender bike", "ids": ids, "semantic": semantic}), 1, id)
		check.Expect(hit["detail_revision"], detail["detail_revision"], "snippet revision")
		check.Expect(hit["snippet"], preview, "matching preview")
		check.Expect(hit["snippet_range"], Object{"start": offset, "end": offset + 220}, "preview offsets")
	}
	// Accent-free FTS queries can match well beyond the opening text.
	hit := top(app.Search(Object{"q": "cafe", "ids": ids}), 1, id)
	end := utf8.RuneCountInString(body)
	check.Expect(hit["snippet_range"], Object{"start": end - 4 - 55, "end": end}, "accented result range")
	check.That(strings.HasSuffix(check.String(hit["snippet"]), "Café"), "missing accented match")
	absent(top(app.Search(Object{"q": "terrace", "ids": ids}), 1, id), "snippet_range")
}

func bm25(lib *runner.Library) {
	root := filepath.Join(lib.Root, "bm25")
	rt := lib.Runtime
	old := runner.Configured(root, rt.URL, map[string]string{"LOOM_RERANK_MODEL": ""})
	defer old.Stop()
	// The first three share a word set. Only term frequency and title
	// weight break the tie among their deterministic vector scores.
	var docs []fixtures.Document
	for i, item := range [][2]string{
		{"Grove note", "Marigold note grove note"},
		{"Note grove", "Marigold marigold marigold note"},
		{"Marigold note", "Grove note grove note"},
		{"Alpine plants", "Café on a hillside forest trail"},
		{"Bicycle storage", "Bicycle storage"},
	} {
		docs = append(docs, fixtures.Document{
			Name: fmt.Sprintf("plants-%d.png", i), Bytes: fixtures.Stamp([3]byte{byte(i), 96, 28}),
			Title: item[0], Record: Object{"pages": 1, "markdown": item[1]},
		})
	}
	ids := uploadFixtures(lib, old, docs, 15)
	single, repeated, title, other, storage := ids[0], ids[1], ids[2], ids[3], ids[4]
	ranked := []int64{title, repeated, single}
	check.Expect(rankedIDs(old, "marigold", false), ranked, "BM25 title weighting")
	check.Expect(rankedIDs(old, "marigold", true), []int64{title, repeated, single, other, storage}, "fused title weighting")

	// Only the alpine scan matches "on". Twice-normalized cosine weight
	// puts the bicycle synonym first until a stronger word wins.
	check.Expect(rankedIDs(old, "bike on loan", false), []int64{other}, "sole lexical match")
	check.Expect(rankedIDs(old, "bike on loan", true), []int64{storage, other, single, repeated, title}, "weak lexical vote")
	check.Expect(rankedIDs(old, "bike hillside", true), []int64{other, storage, single, repeated, title}, "strong lexical vote")
	check.Expect(rankedIDs(old, "cafe", true), []int64{other, single, repeated, title, storage}, "constant cosine and folded accent")
	rt.Embeddings.Fail.Store(true)
	fallback := rankedIDs(old, "marigold absentterm", true)
	rt.Embeddings.Fail.Store(false)
	check.Expect(fallback, ranked, "embedding fallback")
	check.Expect(rankedIDs(old, `"cafe" NOT (missing:*`, false), []int64{other}, "literal FTS query")
	check.Expect(rankedIDs(old, ":::***()", false), []int64{}, "empty FTS query")
	top(old.Search(Object{"q": "marigold", "ids": fmt.Sprintf("%d,%d", single, other)}), 1, single)
	old.Stop()

	// Recreate a v5 library with a vector index but no FTS.
	legacyDB := check.Must(sql.Open("sqlite", filepath.Join(root, "loom.sqlite")))
	check.Must(legacyDB.Exec(`DROP TRIGGER documents_fts_insert;
        DROP TRIGGER documents_fts_update;
        DROP TRIGGER documents_fts_delete;
        DROP TABLE documents_fts;
        PRAGMA user_version=5;`))
	check.OK(legacyDB.Close())
	before := len(rt.Embeddings.Calls())
	app := runner.Start(root, rt.URL)
	defer app.Stop()
	app.Wait(len(docs), 15)
	check.Expect(rankedIDs(app, "marigold", false), ranked, "migrated FTS ranking")
	check.Expect(len(rt.Embeddings.Calls()), before, "FTS backfill regenerated compatible vectors")

	lib.Fixtures(Object{docs[2].Key(): Object{"pages": 1, "markdown": "# Sunflower beds\n\nबागवानी की किताब"}})
	app.Do(app.Request("POST", fmt.Sprintf("/documents/%d/reprocess", title), nil), 202)
	db := app.DB()
	defer db.Close()
	runner.Until("replacement OCR publication", func() bool {
		return runner.Scalar[int](db, "SELECT count(*) FROM ocr_refresh WHERE document_id=? AND state='applied'", title) > 0
	})
	app.Wait(len(docs), 15)
	lib.Fixtures(nil)
	check.Expect(rankedIDs(app, "marigold", false), []int64{repeated, single}, "removed previous title posting")
	check.Expect(rankedIDs(app, "sunflower", false), []int64{title}, "replacement posting")
	repeatedPassage(lib, app, len(docs))
	check.Expect(rankedIDs(app, "किताब", false), []int64{title}, "vowel signs keep the word together")
	app.Delete(title)
	check.Expect(rankedIDs(app, "sunflower", false), []int64{}, "deleted posting")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM documents_fts WHERE documents_fts MATCH 'sunflower'"), 0, "orphaned FTS postings")
	app.Audit()
}
