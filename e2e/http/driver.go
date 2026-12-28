package api

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

type Session struct {
	Lib               *runner.Library
	selected, created int64
	page              int
}

func (s *Session) id() int64 {
	check.That(s.selected > 0, "no open document")
	return s.selected
}

func (s *Session) detail() Object {
	id := s.id()
	doc := s.Lib.Backend.JSON(documentPath(id))
	check.That(check.Int(doc["id"]) == id, "wrong document returned by detail endpoint")
	return doc
}

func (s *Session) documentCount() int {
	n := len(s.Lib.IDs)
	if s.created != 0 {
		n++
	}
	return n
}

func (s *Session) openNew(response Object, temporary bool) Object {
	id := check.Int(response["id"])
	check.That(id > 0 && id != s.created, "invalid new document ID %d", id)
	for _, seed := range s.Lib.IDs {
		check.That(seed != id, "reused seed document ID %d", id)
	}
	// The runner binds the actual upload ID only after inspecting our result.
	expected := s.documentCount() + 1
	if temporary {
		check.That(s.created == 0, "a temporary document is already open")
		s.created = id
	}
	s.selected, s.page = id, 0
	s.Lib.Backend.Wait(expected, 30)
	return s.detail()
}

func (s *Session) upload(file, title string) Object {
	l := s.Lib
	name, seed := l.Uploads[file]
	check.That(seed || file == fixtures.Scan, "unknown upload file %s", file)
	upload := fixtures.Document{Name: file, Title: title, Bytes: check.Must(os.ReadFile(filepath.Join(l.Root, "uploads", file)))}
	previous := s.created
	if seed {
		check.That(bytes.Equal(upload.Bytes, l.Doc(name).Bytes), "staged upload changed")
		previous = l.IDs[name]
	}
	r := l.Backend.Do(l.Backend.UploadRequest(upload), 0)
	check.That(r.Status == 200 || r.Status == 201, "upload %s returned HTTP %d: %.1024s", file, r.Status, r.Body)
	response := r.JSON()
	var saved Object
	if r.Status == 201 {
		check.That(previous == 0, "server created another copy of %s", file)
		saved = s.openNew(response, !seed)
	} else {
		id := check.Int(response["id"])
		check.That(id > 0 && previous == id, "unexpected reused upload ID for %s", file)
		s.selected, s.page = id, 0
		l.Backend.Wait(s.documentCount(), 30)
		saved = s.detail()
		check.Expect(response["title"], saved["title"], "duplicate title")
	}
	observed := opened(saved)
	observed["duplicate"] = false
	if duplicate, ok := response["upload_duplicate"]; ok {
		observed["duplicate"] = duplicate
	}
	return observed
}

func opened(doc Object) Object { return Object{"document": doc["id"], "title": doc["title"]} }

func count(app *runner.Backend) Object {
	return Object{"count": app.JSON("/documents?limit=1")["total"]}
}

func documents(list Object) Object {
	ids := []any{}
	for _, d := range check.Rows(list["documents"]) {
		ids = append(ids, check.Int(d["id"]))
	}
	check.Expect(list["total"], len(ids), "document list total")
	return Object{"documents": ids, "count": list["total"]}
}

func (s *Session) Perform(input Object) Object {
	lib := s.Lib
	app := lib.Backend
	action := check.String(input["action"])
	switch action {
	case "start":
		*s = Session{Lib: lib}
		return count(app)
	case "search":
		results := app.Search(Object{"q": input["query"], "semantic": true})
		docs := check.Rows(results["documents"])
		hits := []any{}
		for _, d := range docs[:min(2, len(docs))] {
			hits = append(hits, d["id"])
		}
		observed := Object{"hits": hits}
		if len(docs) > 0 {
			observed["document"], observed["text"] = docs[0]["id"], docs[0]["snippet"]
		}
		return observed
	case "open":
		name := check.String(input["document"])
		id := lib.IDs[name]
		if name == runner.Created {
			id = s.created
		}
		check.That(id > 0, "unknown document %s", name)
		s.selected, s.page = id, 0
		doc := s.detail()
		original := app.Do(app.Get(documentPath(id)+"/file?variant=original"), 200).Body
		check.That(len(original) > 0, "empty original file")
		if name != runner.Created {
			check.That(bytes.Equal(original, lib.Doc(name).Bytes), "original file changed")
		}
		return opened(doc)
	case "read":
		doc := s.detail()
		text := check.String(doc["content"])
		if s.page != 0 {
			text = PageText(doc, s.page)
		}
		return Object{"text": text, "images": loadedImages(app, doc, s.page, text)}
	case "collect", "createCollection":
		name := check.String(input["name"])
		description, _ := input["description"].(string)
		id := Save(app, 0, name, description)
		if action == "collect" {
			SetMember(app, id, s.id(), true)
		}
		row := collection(app, name)
		check.Expect(row["id"], id, "saved collection ID")
		return Object{"collection": row["name"]}
	case "relaunch":
		s.selected, s.page = 0, 0
		app.HTTP.CloseIdleConnections()
		app.HTTP = &http.Client{Transport: &http.Transport{}, Timeout: 20 * time.Second}
		return count(app)
	case "checkCollection":
		row := collection(app, check.String(input["name"]))
		list := app.JSON(fmt.Sprintf("/documents?collection=%d&limit=100", check.Int(row["id"])))
		check.Expect(row["count"], list["total"], "collection count")
		return documents(list)
	case "deleteCollection":
		row := collection(app, check.String(input["name"]))
		app.Send("DELETE", fmt.Sprintf("/collections/%d", check.Int(row["id"])), nil, 204)
		return count(app)
	case "page":
		n := int(check.Int(input["number"]))
		check.That(n > 0, "pages are one-based")
		path := fmt.Sprintf("/documents/%d/thumbnail?page=%d&width=192", s.id(), n)
		decoded(app.Do(app.Get(path), 200).Body)
		page := pageRange(s.detail(), n)
		s.page = n
		return Object{"page": check.Int(page["page"])}
	case "reprocess":
		return opened(reprocess(app, s.detail()))
	case "upload":
		return s.upload(check.String(input["file"]), check.String(input["title"]))
	case "inspectScan":
		doc := s.detail()
		original := RevisionBytes(app, doc, "file?variant=original")
		modified := RevisionBytes(app, doc, "file?variant=modified")
		check.That(bytes.Equal(original, check.Must(os.ReadFile(filepath.Join(lib.Root, "uploads", fixtures.Scan)))), "original scan changed")
		return Object{"orientation": orientation(modified), "originalOrientation": orientation(original)}
	case "checkDuplicate":
		matches := check.Rows(s.detail()["duplicate_matches"])
		check.That(len(matches) > 0 && matches[0]["kind"] == "text", "no matching OCR duplicate")
		return Object{"document": matches[0]["id"]}
	case "duplicates":
		list := app.JSON("/documents?duplicates=true&limit=100")
		check.Expect(list["duplicate_total"], list["total"], "duplicate count")
		return documents(list)
	case "deleteCreated":
		id := s.created
		check.That(id > 0 && s.id() == id, "temporary document is not selected")
		app.Delete(id)
		app.Do(app.Get(documentPath(id)), 404)
		*s = Session{Lib: lib}
		return count(app)
	case "merge":
		var sources []Object
		for _, name := range check.Array(input["documents"]) {
			id := lib.IDs[check.String(name)]
			check.That(id > 0, "unknown source document %s", name)
			doc := app.JSON(documentPath(id))
			sources = append(sources, Object{"id": id, "revision": doc["revision"]})
		}
		req := app.Request("POST", "/documents/merge", Object{"sources": sources, "delete_sources": false})
		req.Header.Set("Idempotency-Key", uuid.NewString())
		return opened(s.openNew(app.Do(req, 201).JSON(), true))
	case "editPages":
		id := s.id()
		check.That(id == s.created, "refusing to edit a corpus document")
		before := s.detail()
		order := check.Array(input["order"])
		doc := app.Send("PUT", documentPath(id)+"/pages", Object{"revision": before["revision"], "pages": order}, 200)
		check.That(check.Int(doc["id"]) == id && doc["revision"] != before["revision"], "invalid revision after edit")
		app.Wait(len(lib.IDs)+1, 30)
		saved := s.detail()
		check.Expect(saved["pages"], len(order), "edited page count")
		s.page = 0
		return opened(saved)
	default:
		check.That(false, "unsupported HTTP action %q", action)
	}
	return nil
}
