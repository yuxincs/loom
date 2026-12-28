package regressions

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	pdf "github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/yuxincs/loom/e2e/fixtures"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
	"golang.org/x/image/draw"
)

func correction(page, clockwise int, deskew float64) Object {
	return Object{"page": page, "clockwise": clockwise, "deskew": deskew, "confidence": 0.96875}
}

func correctedFixture(doc fixtures.Document, corrections []Object) Object {
	record := maps.Clone(doc.Record)
	record["page_corrections"] = corrections
	return record
}

func scanImage(data []byte) image.Image {
	im, _, err := image.Decode(bytes.NewReader(data))
	check.OK(err)
	return im
}

// Compare coarse luminance so the assertion tolerates resampling and JPEG
// compression. Rotate the reference independently of the backend.
func sampleScan(im image.Image, clockwise int) []byte {
	const side = 32
	small := image.NewGray(image.Rect(0, 0, side, side))
	draw.BiLinear.Scale(small, small.Rect, im, im.Bounds(), draw.Src, nil)
	sample := make([]byte, side*side)
	for y := range side {
		for x := range side {
			u, v := x, y
			for turn := 0; turn < clockwise; turn += 90 {
				u, v = side-1-v, u
			}
			sample[v*side+u] = small.GrayAt(x, y).Y
		}
	}
	return sample
}

func sampleDifference(a, b []byte) int {
	total := 0
	for i, v := range a {
		total += int(max(v, b[i]) - min(v, b[i]))
	}
	return total
}

func readExportedPage(path string, page int) image.Image {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	n := strconv.Itoa(page)
	cmd := exec.CommandContext(ctx, "pdftocairo", "-png", "-singlefile", "-f", n, "-l", n, "-scale-to", "432", path, "-")
	return scanImage(check.Must(cmd.Output()))
}

func modifiedScan(app *runner.Backend, doc Object, ext string) []byte {
	data := api.RevisionBytes(app, doc, "file?variant=modified")
	id := check.Int(doc["id"])
	output := app.PublishedFile(id)
	check.Expect(filepath.Ext(output), "."+ext, "export extension")
	check.That(doc["modified"] == true && check.Must(os.Lstat(output)).Mode().IsRegular(), "missing modified file")
	check.That(bytes.Equal(check.Must(os.ReadFile(output)), data), "different exported and downloaded bytes")
	request := app.Get(fmt.Sprintf("/documents/%d/file?variant=modified", id))
	request.Header.Set("Range", "bytes=1-10")
	response := app.Do(request, 206)
	check.Expect(response.Header.Get("Content-Type"), doc["mime"], "modified content type")
	check.That(bytes.Equal(response.Body, data[1:11]), "incorrect modified byte range")
	for page := 1; page <= int(check.Int(doc["pages"])); page++ {
		var exported image.Image
		if ext == "pdf" {
			exported = readExportedPage(output, page)
		} else {
			exported = scanImage(data)
		}
		preview := scanImage(api.RevisionBytes(app, doc, fmt.Sprintf("thumbnail?width=288&page=%d", page)))
		ratio := func(im image.Image) float64 { return float64(im.Bounds().Dx()) / float64(im.Bounds().Dy()) }
		check.That(math.Abs(ratio(exported)-ratio(preview)) < 0.015, "incorrect export proportions")
		reference := sampleScan(preview, 0)
		ink := 0
		for _, value := range reference {
			ink += 255 - int(value)
		}
		diff := sampleDifference(reference, sampleScan(exported, 0))
		check.That(diff*2 < ink, "export differs from preview on page %d, error %d / ink %d", page, diff, ink)
	}
	return data
}

func checkPreview(app *runner.Backend, doc Object, page, clockwise int, skew float64) {
	url := fmt.Sprintf("thumbnail?width=288&page=%d", page)
	raw := scanImage(api.RevisionBytes(app, doc, url+"&original=true"))
	shown := scanImage(api.RevisionBytes(app, doc, url))
	w, h := float64(raw.Bounds().Dx()), float64(raw.Bounds().Dy())
	check.That(math.Abs(w-math.Floor(h*3/4)) <= 1, "transformed original")
	if clockwise%180 != 0 {
		w, h = h, w
	}
	s, c := math.Sincos(math.Abs(skew) * math.Pi / 180)
	ratio := (w*c + h*s) / (h*c + w*s)
	check.That(math.Abs(float64(shown.Bounds().Dx())-ratio*float64(shown.Bounds().Dy())) <= 2.5,
		"incorrect preview bounds on page %d: %v, expected aspect %f", page, shown.Bounds(), ratio)
	if skew == 0 {
		actual := sampleScan(shown, 0)
		check.That(sampleDifference(actual, sampleScan(raw, clockwise)) < sampleDifference(actual, sampleScan(raw, (clockwise+180)%360)),
			"wrong rotation direction on page %d", page)
	}
}

func verifyPDFStreams(original, corrected []byte) {
	pdf.DisableConfigDir()
	ctx := context.Background()
	read := func(data []byte) *model.Context {
		cfg := model.NewStatelessConfiguration()
		cfg.Offline = true
		return check.Must(pdf.ReadAndValidate(ctx, bytes.NewReader(data), cfg))
	}
	source, target := read(original), read(corrected)
	content := func(doc *model.Context, n int) []byte {
		d, _, _, err := doc.PageDict(ctx, n, false)
		check.OK(err)
		return check.Must(doc.PageContent(d, n))
	}
	check.That(source.PageCount > 0 && source.PageCount == target.PageCount, "PDF page count changed")
	for n := 1; n <= source.PageCount; n++ {
		stream := content(source, n)
		check.That(len(stream) > 0 && bytes.Contains(content(target, n), stream), "lost text or vectors on PDF page %d", n)
	}
}

// Corrections follow physical sheets into modified downloads while the
// first upload and the current uncorrected file remain independent.
func orientation(lib *runner.Library) {
	root := filepath.Join(lib.Root, "orientation")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	defer lib.Fixtures(nil)
	ledger, invoice, hotel := lib.Doc("ledger"), lib.Doc("january"), lib.Doc("hotel")
	initial := []Object{correction(1, 90, 0), correction(2, 0, -4)}
	upsideDown := []Object{correction(1, 180, 0)}
	lib.Fixtures(Object{
		ledger.Key():  correctedFixture(ledger, initial),
		invoice.Key(): correctedFixture(invoice, []Object{correction(1, 270, 0)}),
		hotel.Key():   correctedFixture(hotel, upsideDown),
	})
	upload := func(doc fixtures.Document) string { return fmt.Sprintf("/documents/%d", app.Upload(doc)) }
	book, bill, photo := upload(ledger), upload(invoice), upload(hotel)
	app.Wait(3, 15)
	lib.Fixtures(nil)
	before := app.JSON(book)
	check.Expect(before["page_corrections"], initial, "initial corrections")
	for path, src := range map[string]fixtures.Document{book: ledger, bill: invoice, photo: hotel} {
		doc := app.JSON(path)
		for _, variant := range []string{"file", "file?variant=original"} {
			check.That(bytes.Equal(api.RevisionBytes(app, doc, variant), src.Bytes), "changed %s for %s", variant, path)
		}
	}
	first := modifiedScan(app, before, "pdf")
	output := app.PublishedFile(check.Int(before["id"]))
	check.Expect(output, filepath.Join(root, "modified", "Greenhouse Supply Ledger.pdf"), "published ledger filename")
	check.OK(os.Remove(output))
	check.That(bytes.Equal(api.RevisionBytes(app, before, "file?variant=modified"), first), "regenerated PDF changed")
	check.That(check.Must(os.Lstat(output)).Mode().IsRegular() && bytes.Equal(check.Must(os.ReadFile(output)), first), "PDF was not regenerated")
	verifyPDFStreams(ledger.Bytes, first)
	modifiedScan(app, app.JSON(bill), "png")
	modifiedScan(app, app.JSON(photo), "jpg")
	app.Stop()

	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	saved := app.JSON(book)
	check.Expect(saved["page_corrections"], initial, "persisted corrections")
	check.Expect(saved["revision"], before["revision"], "persisted revision")
	checkPreview(app, saved, 1, 90, 0)
	checkPreview(app, saved, 2, 0, -4)
	checkPreview(app, app.JSON(bill), 1, 270, 0)
	checkPreview(app, app.JSON(photo), 1, 180, 0)
	app.Stop()

	// Changing transforms alone must invalidate stale exports and preserve
	// embeddings for identical transcripts.
	count := len(lib.Runtime.Embeddings.Calls())
	updated := []Object{correction(1, 270, 0), correction(2, 0, 3.5)}
	lib.Fixtures(Object{ledger.Key(): correctedFixture(ledger, updated), hotel.Key(): correctedFixture(hotel, upsideDown)})
	bulkRefresh(root, lib.Runtime.URL, "--start")
	lib.Fixtures(nil)
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	waitRefreshApplied(app, 3)
	app.Wait(3, 15)
	revised, cleared := app.JSON(book), app.JSON(bill)
	check.That(revised["content"] == before["content"] && len(lib.Runtime.Embeddings.Calls()) == count, "unnecessary reembedding")
	check.Expect(revised["page_corrections"], updated, "updated corrections")
	check.That(revised["revision"] != before["revision"], "stale revision")
	check.Expect(cleared["page_corrections"], []Object{}, "cleared corrections")
	_, modified := cleared["modified"]
	check.That(!modified && bytes.Equal(api.RevisionBytes(app, cleared, "file?variant=modified"), invoice.Bytes), "unchanged scan was modified")
	invoiceFile := app.PublishedFile(check.Int(cleared["id"]))
	check.Expect(invoiceFile, filepath.Join(root, "modified", "Orchard Power Invoice.png"), "invoice filename")
	check.That(check.Must(os.Lstat(invoiceFile)).Mode()&os.ModeSymlink != 0, "missing unmodified scan symlink")
	check.That(!bytes.Equal(modifiedScan(app, revised, "pdf"), first), "stale PDF corrections")
	check.That(bytes.Equal(api.RevisionBytes(app, revised, "file"), ledger.Bytes), "changed source PDF")
	checkPreview(app, cleared, 1, 0, 0)
	old := check.String(before["revision"])
	app.Do(app.Get(book+"/file?variant=modified&revision="+old), 409)
	app.Do(app.Get(book+"/thumbnail?revision="+old), 409)
	app.Send("PUT", book+"/pages", Object{"revision": old, "pages": []int{2, 1}}, 409)

	// Merge a corrected photo, two corrected sheets and an upright image,
	// discard the photo and move the deskewed sheet to the front.
	source := func(doc Object) Object { return Object{"id": doc["id"], "revision": doc["revision"]} }
	req := app.Request("POST", "/documents/merge", Object{"sources": []Object{source(app.JSON(photo)), source(revised), source(cleared)}})
	req.Header.Set("Idempotency-Key", "orientation")
	merged := app.Do(req, 201).JSON()
	check.Expect(merged["page_corrections"], []Object{correction(1, 180, 0), correction(2, 270, 0), correction(3, 0, 3.5)}, "merged corrections")
	app.Wait(4, 15)
	original := api.RevisionBytes(app, merged, "file?variant=original")
	modifiedScan(app, merged, "pdf")
	moved := app.Send("PUT", fmt.Sprintf("/documents/%d/pages", check.Int(merged["id"])), Object{"revision": merged["revision"], "pages": []int{3, 4, 2}}, 200)
	check.Expect(moved["page_corrections"], []Object{correction(1, 0, 3.5), correction(3, 270, 0)}, "moved corrections")
	checkPreview(app, moved, 1, 0, 3.5)
	checkPreview(app, moved, 2, 0, 0)
	checkPreview(app, moved, 3, 270, 0)
	check.That(bytes.Equal(api.RevisionBytes(app, moved, "file?variant=original"), original), "edited original changed")
	check.That(!bytes.Equal(modifiedScan(app, moved, "pdf"), api.RevisionBytes(app, moved, "file")), "missing editor correction")
	app.Wait(4, 15)
	app.Audit()
	fmt.Println("ok   orientation, deskew, untouched downloads, correction refresh and page remapping")
}
