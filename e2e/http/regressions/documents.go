package regressions

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func absent(obj Object, keys ...string) {
	for _, key := range keys {
		_, exists := obj[key]
		check.That(!exists, "unexpected response field %q", key)
	}
}

func project(obj Object, keys ...string) Object {
	out := Object{}
	for _, key := range keys {
		out[key] = obj[key]
	}
	return out
}

func documents(lib *runner.Library) {
	app := lib.Backend
	var details []Object
	available := 0
	summaries := check.Rows(app.JSON("/documents?limit=100")["documents"])
	var lastID int64
	for _, doc := range lib.Docs {
		check.Run(doc.Name, func() {
			id := lib.IDs[doc.Name]
			lastID = max(lastID, id)
			path := fmt.Sprintf("/documents/%d", id)
			detail := app.JSON(path)
			i := slices.IndexFunc(summaries, func(row Object) bool { return check.Int(row["id"]) == id })
			check.That(i >= 0, "missing summary")
			summary := summaries[i]
			check.That(check.String(detail["detail_revision"]) != "", "empty detail revision")
			for _, field := range []string{"revision", "detail_revision"} {
				check.Expect(summary[field], detail[field], field)
			}
			absent(summary, "content", "images", "correspondent", "snippet_range")
			absent(detail, "type", "modified", "correspondent", "snippet_range")
			check.Expect(detail["collection_ids"], []any{}, "initial collections")
			check.That(detail["original"] == true && detail["status"] == "ready" && check.String(detail["content"]) != "", "expected a ready document")
			check.Expect(detail["pages"], doc.Record["pages"], "page count")
			ext := map[string]string{"application/pdf": "pdf", "image/png": "png", "image/jpeg": "jpg"}[check.String(detail["mime"])]
			check.That(ext != "", "unexpected fixture format")
			output := app.PublishedFile(id)
			title := check.String(detail["title"])
			check.Expect(output, filepath.Join(app.Root, "modified", title+"."+ext), "published name")
			link := check.Must(os.Readlink(output))
			check.That(!filepath.IsAbs(link) && strings.HasPrefix(link, "../originals/"), "bad original symlink %q", link)
			check.That(check.Must(os.Stat(output)).Mode().Perm()&0222 == 0, "writable original")
			check.That(bytes.Equal(check.Must(os.ReadFile(output)), doc.Bytes), "changed published file")
			for _, variant := range []string{"source", "original", "modified"} {
				data := app.Do(app.Get(path+"/file?variant="+variant), 200).Body
				check.That(bytes.Equal(data, doc.Bytes), "changed %s file", variant)
			}
			app.Do(app.Get(path+"/file?variant=invalid"), 400)
			if doc.Title != "" {
				check.Expect(title, doc.Title, "specified title")
			}
			download := app.Do(app.Get(path+"/file"), 200)
			wholeDownload(download, len(doc.Bytes))
			check.That(bytes.Equal(download.Body, doc.Bytes), "changed download")
			check.Must(jpeg.DecodeConfig(bytes.NewReader(app.Do(app.Get(path+"/thumbnail?width=96"), 200).Body)))
			check.Expect(detail["content"], doc.Record["markdown"], "transcript")
			available += checkImages(lib, doc, id, check.Rows(detail["images"]))
			details = append(details, project(detail, "title", "mime", "pages", "page_ranges", "images", "snippet"))
		})
	}
	downloadRanges(lib)
	check.Expect(len(lib.Runtime.Embeddings.Calls()), 6, "passage count after setup")
	snapshot("library", "documents", details)
	db := app.DB()
	defer db.Close()
	unique := runner.Scalar[int](db, "SELECT count(DISTINCT sha256) FROM document_images")
	check.That(available == 3 && unique == 2, "missing shared PNG")
	rows := check.Must(db.Query("SELECT ordinal,context,text FROM document_chunks WHERE document_id=? ORDER BY ordinal", lib.IDs["ledger"]))
	defer rows.Close()
	var table []Object
	for rows.Next() {
		var ordinal int
		var context, text string
		check.OK(rows.Scan(&ordinal, &context, &text))
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		chars := utf8.RuneCountInString(text) + utf8.RuneCountInString(context)
		check.That(chars <= 1500, "oversized table chunk %d", ordinal)
		table = append(table, Object{"ordinal": ordinal, "context": context, "first": lines[0], "last": lines[len(lines)-1], "chars": chars})
	}
	check.OK(rows.Err())
	check.That(len(table) > 1, "oversized table did not split")
	snapshot("library", "table_chunks", table)
	app.Do(app.Get(fmt.Sprintf("/documents/%d", lastID+1)), 404)
	app.Do(app.Get("/documents?limit=0"), 400)
	req := app.Get("/documents")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	app.Do(req, 403)
	var data bytes.Buffer
	form := multipart.NewWriter(&data)
	check.OK(form.WriteField("file", "invalid"))
	check.OK(form.Close())
	req = check.Must(http.NewRequest("POST", app.URL+"/documents", &data))
	req.Header.Set("Content-Type", form.FormDataContentType())
	app.Do(req, 415)
	app.Audit()
}

func checkImages(lib *runner.Library, doc fixtures.Document, id int64, images []Object) int {
	app := lib.Backend
	figures := check.Decode[[]Object](check.JSON(doc.Record["figures"]))
	check.Expect(len(images), len(figures), "image count")
	for i, image := range images {
		imageID := check.Int(image["id"])
		path := func(id int64) string { return fmt.Sprintf("/documents/%d/images/%d", id, imageID) }
		r := app.Do(app.Get(path(id)), 200)
		check.Expect(r.Header.Get("Content-Type"), "image/png", "image type")
		pixels := check.Must(png.Decode(bytes.NewReader(r.Body)))
		check.Expect(pixels.Bounds().Dx(), image["width"], "image width")
		check.Expect(pixels.Bounds().Dy(), image["height"], "image height")
		check.That(check.Equal(fixtures.Integers(r.Body), figures[i]["png"]), "changed PNG bytes")
		other := lib.IDs["january"]
		if id == other {
			other = lib.IDs["bicycle"]
		}
		app.Do(app.Get(path(other)), 404)
	}
	return len(images)
}

func wholeDownload(r runner.Response, size int) {
	check.Expect(r.Header.Get("Accept-Ranges"), "bytes", "range support")
	check.Expect(r.Header.Get("Content-Length"), strconv.Itoa(size), "download length")
	check.That(r.Header.Values("Content-Range") == nil, "unexpected content range")
	check.That(strings.HasPrefix(r.Header.Get("Content-Disposition"), "attachment;"), "missing attachment header")
}

func downloadRanges(lib *runner.Library) {
	app := lib.Backend
	pdf := lib.Doc("ledger").Bytes
	size := len(pdf)
	path := fmt.Sprintf("/documents/%d", lib.IDs["ledger"])
	revision := check.String(app.JSON(path)["revision"])
	file := path + "/file?revision=" + url.QueryEscape(revision)
	get := func(spec string) *http.Request {
		req := app.Get(file)
		req.Header.Set("Range", spec)
		return req
	}
	req := get("bytes=0-4")
	req.Method = "HEAD"
	head := app.Do(req, 200)
	wholeDownload(head, size)
	name := head.Header.Get("Content-Disposition")
	check.That(len(head.Body) == 0, "HEAD included file body")
	for _, part := range []struct {
		spec       string
		start, end int
	}{
		{"bytes=0-0", 0, 1}, {"BYTES=0012-0031", 12, 32}, {"bytes=129-", 129, size}, {"bytes=-19", size - 19, size},
		{"bytes=87-18446744073709551616", 87, size}, {"bytes=-999999", 0, size},
	} {
		check.Run(part.spec, func() {
			r := app.Do(get(part.spec), 206)
			for key, value := range map[string]string{
				"Accept-Ranges": "bytes", "Content-Type": "application/pdf", "Content-Disposition": name,
				"Cache-Control": "private, no-store", "Content-Length": strconv.Itoa(part.end - part.start),
				"Content-Range": fmt.Sprintf("bytes %d-%d/%d", part.start, part.end-1, size),
			} {
				check.Expect(r.Header.Get(key), value, key)
			}
			check.That(bytes.Equal(r.Body, pdf[part.start:part.end]), "partial download bytes")
		})
	}
	for _, spec := range []string{fmt.Sprintf("bytes=%d-", size), "bytes=10-4", "bytes=-0", "bytes=18446744073709551616-"} {
		r := app.Do(get(spec), 416)
		check.Expect(r.Header.Get("Accept-Ranges"), "bytes", "range support")
		check.Expect(r.Header.Get("Content-Range"), fmt.Sprintf("bytes */%d", size), spec)
		check.That(r.Header.Get("Content-Length") == "0" && len(r.Body) == 0, "unexpected 416 body for %s", spec)
	}
	repeated, old := get("bytes=0-4"), get("bytes=0-4")
	repeated.Header.Add("Range", "bytes=20-30")
	old.Header.Set("If-Range", `"older"`)
	for _, req := range []*http.Request{get("items=0-4"), get("bytes=invalid"), get("bytes=0-4,20-30"), repeated, old} {
		r := app.Do(req, 200)
		check.That(r.Header.Values("Content-Range") == nil && bytes.Equal(r.Body, pdf), "invalid range should return full file for %v", req.Header)
	}
	stale := app.Get(path + "/file?revision=stale")
	stale.Header.Set("Range", "bytes=-0")
	r := app.Do(stale, 409)
	check.That(r.Header.Values("Content-Range") == nil, "stale revision leaked file size")
}
