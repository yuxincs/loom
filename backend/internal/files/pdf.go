package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/fault"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"github.com/yuxincs/loom/backend/internal/pages"
)

// Rotate PDF pages without rasterizing text, fonts, links or vector artwork.
func correctPDF(src io.ReadSeeker, dst io.Writer, raw string) (err error) {
	defer fault.Catch(&err)
	ctx := context.Background()
	// Never read or write configuration in the service account's home directory.
	cfg := model.NewStatelessConfiguration()
	cfg.Offline = true
	cfg.Cmd = model.ROTATE
	cfg.WriteObjectStream = false
	cfg.WriteXRefStream = false
	doc, err := api.ReadAndValidate(ctx, src, cfg)
	if err != nil {
		return err
	}
	if doc.PageCount == 0 {
		return errors.New("no readable PDF pages")
	}
	changes, err := pages.RestoreCorrections(&raw, doc.PageCount)
	if err != nil {
		return err
	}
	// Append an incremental PDF update. Full rewrites inject the current
	// timestamp and a new document ID even for identical corrections.
	doc.Write.Increment = doc.Write.OffsetPrevXRef != nil
	for _, change := range changes {
		page, ref, attrs, err := doc.PageDict(ctx, change.Page, false)
		if err != nil {
			return err
		}
		if change.Clockwise != 0 {
			page["Rotate"] = types.Integer(((attrs.Rotate % 360) + 360 + change.Clockwise) % 360)
		}
		if change.Deskew != 0 {
			if err := deskewPDFPage(doc, page, attrs, change.Deskew); err != nil {
				return err
			}
		}
		doc.Write.IncrementWithObjNr(ref.ObjectNumber.Value())
	}
	if !doc.Write.Increment {
		// Repaired originals without a cross-reference chain need a full write.
		return api.WriteContext(ctx, doc, dst)
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	n, err := io.Copy(dst, src)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(dst, "\n"); err != nil {
		return err
	}
	doc.Write.Offset = n + 1
	return api.WriteIncrement(ctx, doc, dst)
}

func markPDFUpdate(doc *model.Context, obj types.Object) {
	if ref, ok := obj.(types.IndirectRef); ok {
		doc.Write.IncrementWithObjNr(ref.ObjectNumber.Value())
	}
}

type pdfRotation struct {
	cos, sin, dx, dy float64
}

func newPDFRotation(x, y, u, v, tilt float64) pdfRotation {
	// PDF's default coordinates point up, so positive clockwise OCR
	// corrections have a negative angle in the PDF graphics state.
	s, c := math.Sincos(-tilt * math.Pi / 180)
	cx, cy := (x+u)/2, (y+v)/2
	return pdfRotation{c, s, cx - c*cx + s*cy, cy - s*cx - c*cy}
}

func (r pdfRotation) point(x, y float64) (float64, float64) {
	return r.cos*x - r.sin*y + r.dx, r.sin*x + r.cos*y + r.dy
}

func (r pdfRotation) bounds(box *types.Rectangle) types.Array {
	x, y, u, v := box.LL.X, box.LL.Y, box.UR.X, box.UR.Y
	cx, cy := r.point((x+u)/2, (y+v)/2)
	w, h := math.Abs(u-x)/2, math.Abs(v-y)/2
	s, c := math.Abs(r.sin), math.Abs(r.cos)
	rx, ry := w*c+h*s, w*s+h*c
	return types.NewNumberArray(cx-rx, cy-ry, cx+rx, cy+ry)
}

func (r pdfRotation) updateRect(doc *model.Context, dict types.Dict, key string) {
	arr, err := doc.DereferenceArray(dict[key])
	if err != nil || len(arr) != 4 {
		return
	}
	var rect [4]float64
	for i, obj := range arr {
		rect[i], err = doc.DereferenceNumber(obj)
		if err != nil {
			return
		}
	}
	dict[key] = r.bounds(types.NewRectangle(rect[0], rect[1], rect[2], rect[3]))
}

func (r pdfRotation) points(doc *model.Context, points types.Array) {
	for i := 0; i+1 < len(points); i += 2 {
		x, errX := doc.DereferenceNumber(points[i])
		y, errY := doc.DereferenceNumber(points[i+1])
		if errX == nil && errY == nil {
			x, y = r.point(x, y)
			points[i], points[i+1] = types.Float(x), types.Float(y)
		}
	}
}

func (r pdfRotation) annotations(doc *model.Context, page types.Dict) error {
	if page["Annots"] == nil {
		return nil
	}
	notes, err := doc.DereferenceArray(page["Annots"])
	if err != nil {
		return err
	}
	markPDFUpdate(doc, page["Annots"])
	for _, obj := range notes {
		note, err := doc.DereferenceDict(obj)
		if err != nil {
			return err
		}
		markPDFUpdate(doc, obj)
		r.updateRect(doc, note, "Rect")
		for _, key := range []string{"QuadPoints", "Vertices", "L", "CL"} {
			if points, err := doc.DereferenceArray(note[key]); err == nil {
				markPDFUpdate(doc, note[key])
				r.points(doc, points)
			}
		}
		if lines, err := doc.DereferenceArray(note["InkList"]); err == nil {
			markPDFUpdate(doc, note["InkList"])
			for _, line := range lines {
				if points, err := doc.DereferenceArray(line); err == nil {
					markPDFUpdate(doc, line)
					r.points(doc, points)
				}
			}
		}
	}
	return nil
}

func pdfStream(doc *model.Context, data string) (*types.IndirectRef, error) {
	stream, err := doc.NewStreamDictForBuf([]byte(data))
	if err != nil {
		return nil, err
	}
	if err := stream.Encode(); err != nil {
		return nil, err
	}
	ref, err := doc.IndRefForNewObject(*stream)
	if err == nil {
		doc.Write.IncrementWithObjNr(ref.ObjectNumber.Value())
	}
	return ref, err
}

func deskewPDFPage(doc *model.Context, page types.Dict, attrs *model.InheritedPageAttrs, tilt float64) error {
	media, crop := attrs.MediaBox, attrs.CropBox
	if media == nil {
		return errors.New("missing PDF media box")
	}
	if crop == nil {
		crop = media
	}
	x, y := max(crop.LL.X, media.LL.X), max(crop.LL.Y, media.LL.Y)
	u, v := min(crop.UR.X, media.UR.X), min(crop.UR.Y, media.UR.Y)
	if x >= u || y >= v {
		return errors.New("empty PDF crop box")
	}
	r := newPDFRotation(x, y, u, v, tilt)
	// Wrap every original content stream in a single transformed graphics
	// state. Clip before expanding the box so cropped-out marks stay hidden.
	prefix := fmt.Sprintf("q\n%.12f %.12f %.12f %.12f %.12f %.12f cm\n%.12f %.12f %.12f %.12f re W n\n",
		r.cos, r.sin, -r.sin, r.cos, r.dx, r.dy, x, y, u-x, v-y)
	var parts types.Array
	if entry := page["Contents"]; entry != nil {
		obj, err := doc.Dereference(entry)
		if err != nil {
			return err
		}
		switch v := obj.(type) {
		case types.StreamDict:
			parts = types.Array{entry}
		case types.Array:
			parts = v
		default:
			return errors.New("invalid PDF page contents")
		}
		for _, part := range parts {
			if stream, _, err := doc.DereferenceStreamDict(part); err != nil || stream == nil {
				return errors.New("missing PDF page content stream")
			}
		}
	}
	start, err := pdfStream(doc, prefix)
	if err != nil {
		return err
	}
	end, err := pdfStream(doc, "\nQ\n")
	if err != nil {
		return err
	}
	page["Contents"] = append(append(types.Array{*start}, parts...), *end)
	page["MediaBox"] = r.bounds(media)
	page["CropBox"] = r.bounds(types.NewRectangle(x, y, u, v))
	for _, key := range []string{"ArtBox", "BleedBox", "TrimBox"} {
		r.updateRect(doc, page, key)
	}
	return r.annotations(doc, page)
}
