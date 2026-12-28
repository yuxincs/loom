// Package fixtures supplies the synthetic documents and deterministic
// provider used by Loom's disposable backend instances.
package fixtures

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/internal/check"
)

type Object = check.Object

const (
	StampPath = "imgs/input/000_img_in_image_box_0_0_120_80.png"
	PDFStamp  = "imgs/input_page_001/000_img_in_image_box_0_0_120_80.png"
	Scan      = "scan.png"
)

type Document struct {
	Name   string
	Bytes  []byte
	Title  string
	Record Object
}

func Hash(data []byte) string  { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func (d Document) Key() string { return Hash(d.Bytes) }

func PNG(pixels image.Image) []byte {
	var b bytes.Buffer
	check.OK(png.Encode(&b, pixels))
	return b.Bytes()
}

// The fixture wire format represents bytes as JSON arrays.
func Integers(data []byte) []int {
	a := make([]int, len(data))
	for i, b := range data {
		a[i] = int(b)
	}
	return a
}

func Stamp(rgb [3]byte) []byte {
	ink := color.RGBA{rgb[0], rgb[1], rgb[2], 255}
	pixels := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := range 80 {
		for x := range 120 {
			dx, dy := 2*x-83, 2*y-83
			disk := dx*dx+dy*dy <= 72*72
			tick := 5*(x-18) <= 19*(y-46) && 19*(y-46) <= 22*(x-18)
			if x > 37 {
				tick = 33*(67-x) <= 30*(y-18) && 30*(y-18) <= 50*(67-x)
			}
			bars := 86 <= x && x <= 113 && (27 <= y && y <= 36 || 48 <= y && y <= 57)
			c := color.RGBA{255, 255, 255, 255}
			if disk && !tick || bars {
				c = ink
			}
			pixels.SetRGBA(x, y, c)
		}
	}
	return PNG(pixels)
}

var sources = []struct {
	file, title string
	pages       int
	ink         [3]byte
}{
	{"january.png", "", 1, [3]byte{0, 101, 81}},
	{"march.pdf", "Orchard Power March", 1, [3]byte{0, 101, 81}},
	{"bicycle.pdf", "", 1, [3]byte{123, 49, 153}},
	{"hotel.jpg", "", 1, [3]byte{}},
	{"ledger.pdf", "", 2, [3]byte{}},
}

func Stem(file string) string { return strings.TrimSuffix(file, filepath.Ext(file)) }
func Files() []string {
	var names []string
	for _, s := range sources {
		names = append(names, s.file)
	}
	return names
}

func Generate() []Document {
	var docs []Document
	for _, s := range sources {
		name := Stem(s.file)
		markdown := strings.TrimSpace(string(check.Must(os.ReadFile(filepath.Join("e2e/testdata", name+".md")))))
		figures := []Object{}
		if s.ink != [3]byte{} {
			figures = append(figures, Object{"page": 1, "order": 0, "png": Integers(Stamp(s.ink))})
		}
		record := Object{"markdown": markdown, "pages": s.pages, "figures": figures}
		if name == "ledger" {
			first, _, ok := strings.Cut(markdown, "\n| 037 |")
			check.That(ok, "missing ledger page break")
			split := utf8.RuneCountInString(first)
			record["page_ranges"] = []Object{{"page": 1, "start": 0, "end": split}, {"page": 2, "start": split + 1, "end": utf8.RuneCountInString(markdown)}}
		}
		docs = append(docs, Document{Name: name, Bytes: check.Must(os.ReadFile(filepath.Join("e2e/testdata", s.file))), Title: s.title, Record: record})
	}
	return docs
}

func RotatedScan(doc Document) Document {
	orig := check.Must(png.Decode(bytes.NewReader(doc.Bytes)))
	bounds := orig.Bounds()
	rotated := image.NewRGBA(image.Rect(0, 0, bounds.Dy(), bounds.Dx()))
	for y := range bounds.Dy() {
		for x := range bounds.Dx() {
			rotated.Set(bounds.Dy()-1-y, x, orig.At(x+bounds.Min.X, y+bounds.Min.Y))
		}
	}
	doc.Name = Scan
	doc.Bytes = PNG(rotated)
	doc.Record = maps.Clone(doc.Record)
	doc.Record["page_corrections"] = []Object{{"page": 1, "clockwise": 270, "confidence": 0.99, "deskew": 0.0}}
	return doc
}

type SearchDocument struct {
	Group, File string
	Pages       []string
}

func (s SearchDocument) Name() string { return Stem(s.File) }

func (s SearchDocument) Title() string {
	check.That(len(s.Pages) > 0, "missing pages for %s", s.File)
	first, _, _ := strings.Cut(s.Pages[0], "\n")
	title, ok := strings.CutPrefix(first, "# ")
	check.That(ok && strings.TrimSpace(title) != "", "missing OCR title in %s", s.File)
	return title
}

func (s SearchDocument) Load() Document {
	original := check.Must(os.ReadFile(filepath.Join("e2e/testdata/search", s.Group, s.File)))
	var ranges []Object
	offset := 0
	for i, p := range s.Pages {
		start := offset
		offset += utf8.RuneCountInString(p)
		ranges = append(ranges, Object{"page": i + 1, "start": start, "end": offset})
		offset += 2
	}
	markdown := strings.Join(s.Pages, "\n\n")
	check.That(markdown != "", "empty OCR for %s", s.File)
	return Document{Name: s.Name(), Bytes: original, Record: Object{"markdown": markdown, "pages": len(s.Pages), "page_ranges": ranges}}
}
