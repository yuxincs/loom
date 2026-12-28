// Package api translates shared actions into observations over public HTTP.
package api

import (
	"bytes"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"net/url"
	"slices"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

type Object = check.Object

func documentPath(id int64) string { return fmt.Sprintf("/documents/%d", id) }

func pageRange(doc Object, page int) Object {
	ranges := check.Rows(doc["page_ranges"])
	check.That(page >= 1 && page <= len(ranges), "missing page %d", page)
	return ranges[page-1]
}

func PageText(doc Object, page int) string {
	r := pageRange(doc, page)
	start, end := check.Int(r["start"]), check.Int(r["end"])
	body := []rune(check.String(doc["content"]))
	check.That(check.Int(r["page"]) == int64(page) && start >= 0 && start <= end && end <= int64(len(body)), "bad OCR boundaries for page %d", page)
	return string(body[start:end])
}

func RevisionBytes(app *runner.Backend, doc Object, resource string) []byte {
	req := app.Get(documentPath(check.Int(doc["id"])) + "/" + resource)
	query := req.URL.Query()
	query.Set("revision", check.String(doc["revision"]))
	req.URL.RawQuery = query.Encode()
	return app.Do(req, 200).Body
}

// Waiting for indexed chunks alone could observe the previous generation.
func WaitForReprocess(app *runner.Backend, id int64) Object {
	var d Object
	runner.Until("reprocess", func() bool {
		d = app.JSON(documentPath(id))
		_, processing := d["processing_stage"]
		return d["status"] != "processing" && !processing
	})
	return d
}

func reprocess(app *runner.Backend, doc Object) Object {
	id := check.Int(doc["id"])
	path := documentPath(id) + "/reprocess?revision=" + url.QueryEscape(check.String(doc["revision"]))
	app.Send("POST", path, nil, 202)
	d := WaitForReprocess(app, id)
	check.That(d["status"] == "ready" && d["reprocess_failed"] != true, "reprocess failed: %v", d["id"])
	return d
}

func decoded(data []byte) image.Image {
	img, _, err := image.Decode(bytes.NewReader(data))
	check.OK(err)
	return img
}

func orientation(data []byte) string {
	b := decoded(data).Bounds()
	if b.Dx() < b.Dy() {
		return "portrait"
	}
	if b.Dx() > b.Dy() {
		return "landscape"
	}
	return "square"
}

// Repeated references consume manifest entries in reading order, including
// crops that reuse the same source name on different pages.
func loadedImages(app *runner.Backend, doc Object, page int, markdown string) []any {
	images := slices.DeleteFunc(check.Rows(doc["images"]), func(img Object) bool {
		return page != 0 && int(check.Int(img["page"])) != page
	})
	labels := []any{}
	source := []byte(markdown)
	tree := goldmark.DefaultParser().Parse(text.NewReader(source))
	check.OK(ast.Walk(tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		image, ok := n.(*ast.Image)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		index := slices.IndexFunc(images, func(item Object) bool { return item["src"] == string(image.Destination) })
		if index < 0 {
			return ast.WalkContinue, nil
		}
		id := check.Int(images[index]["id"])
		images = slices.Delete(images, index, index+1)
		path := fmt.Sprintf("/documents/%d/images/%d", check.Int(doc["id"]), id)
		data := app.Do(app.Get(path), 200).Body
		check.Must(png.Decode(bytes.NewReader(data)))
		labels = append(labels, imageLabel(image, source))
		return ast.WalkSkipChildren, nil
	}))
	return labels
}

// Image labels may contain nested inline formatting and soft line breaks.
func imageLabel(image *ast.Image, source []byte) string {
	var label bytes.Buffer
	check.OK(ast.Walk(image, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch node := n.(type) {
			case *ast.Text:
				label.Write(node.Value(source))
				if node.SoftLineBreak() {
					label.WriteByte('\n')
				}
			case *ast.String:
				label.Write(node.Value)
			case *ast.AutoLink:
				label.Write(node.Label(source))
			case *ast.RawHTML:
				label.Write(node.Segments.Value(source))
			}
		}
		return ast.WalkContinue, nil
	}))
	return label.String()
}
