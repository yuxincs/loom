//go:build !loomfixtures

package main

import (
	"cmp"
	"context"
	"errors"
	"image"
	"math"
	"slices"

	ort "github.com/microsoft/onnxruntime/go/onnxruntime"
	"golang.org/x/image/draw"
)

func layoutKind(label int) string {
	switch label {
	case 2, 8, 9, 10, 11, 12, 13, 16:
		return "ignore" // margins, footnotes and numbering
	case 3:
		return "chart"
	case 5:
		return "formula"
	case 6:
		return "heading"
	case 7:
		return "caption"
	case 14:
		return "figure"
	case 15:
		return "inline_formula"
	case 17:
		return "paragraph"
	case 20:
		return "seal"
	case 21:
		return "table"
	default:
		return "text"
	}
}

func detectLayout(ctx context.Context, session *ort.Session, page *image.RGBA) ([]ocrRegion, error) {
	const side = 800
	w, h := page.Rect.Dx(), page.Rect.Dy()
	small := image.NewRGBA(image.Rect(0, 0, side, side))
	// CatmullRom uses a temporary width × source-height array of RGBA
	// float64s. Keep memory bounded on unusually large pages.
	var scaler draw.Scaler = draw.CatmullRom
	if max(w, h) > 8192 {
		scaler = draw.ApproxBiLinear
	}
	scaler.Scale(small, small.Rect, page, page.Rect, draw.Src, nil)
	chw := make([]float32, 3*side*side)
	for c := range 3 {
		for i := range side * side {
			chw[c*side*side+i] = float32(small.Pix[4*i+c]) / 255
		}
	}
	outputs, err := predictScan(ctx, session,
		modelInput{"im_shape", []int64{1, 2}, []float32{side, side}},
		modelInput{"image", []int64{1, 3, side, side}, chw},
		modelInput{"scale_factor", []int64{1, 2}, []float32{side / float32(h), side / float32(w)}},
	)
	if err != nil {
		return nil, err
	}
	defer closeTensors(outputs)
	if len(outputs) < 5 {
		return nil, errors.New("missing PP-DocLayoutV4 outputs")
	}
	boxes, err := ort.TensorData[float32](outputs[0])
	if err != nil {
		return nil, err
	}
	count, err := ort.TensorData[int32](outputs[1])
	if err != nil {
		return nil, err
	}
	ids, err := ort.TensorData[int64](outputs[2])
	if err != nil {
		return nil, err
	}
	relative, err := ort.TensorData[float32](outputs[3])
	if err != nil {
		return nil, err
	}
	successor, err := ort.TensorData[float32](outputs[4])
	if err != nil {
		return nil, err
	}
	rows := len(boxes) / 10
	matrix := []int64{1, layoutQueries, layoutQueries}
	if rows > len(ids) || len(boxes)%10 != 0 || len(count) != 1 || count[0] != int32(rows) ||
		!slices.Equal(outputs[0].Shape(), []int64{int64(rows), 10}) ||
		!slices.Equal(outputs[2].Shape(), []int64{1, layoutQueries}) ||
		!slices.Equal(outputs[3].Shape(), matrix) || !slices.Equal(outputs[4].Shape(), matrix) {
		return nil, errors.New("unexpected PP-DocLayoutV4 output shapes")
	}

	type candidate struct {
		label  int
		score  float32
		region ocrRegion
	}
	var candidates []candidate
	var queries []int64
	for i := range rows {
		row := boxes[10*i : 10*i+10]
		for _, v := range row {
			if !finiteLogit(v) {
				return nil, errors.New("invalid layout prediction")
			}
		}
		if row[1] <= 0.3 || row[0] < 0 {
			continue
		}
		// Enclose the four predicted corners in original corrected pixels.
		b := [4]int{w, h, 0, 0}
		for j := 2; j < 10; j += 2 {
			x := int(math.RoundToEven(float64(max(0, min(row[j], float32(w))))))
			y := int(math.RoundToEven(float64(max(0, min(row[j+1], float32(h))))))
			b[0], b[1], b[2], b[3] = min(b[0], x), min(b[1], y), max(b[2], x), max(b[3], y)
		}
		if b[0] >= b[2] || b[1] >= b[3] {
			continue
		}
		label := int(row[0])
		candidates = append(candidates, candidate{label, row[1], ocrRegion{layoutKind(label), b}})
		queries = append(queries, ids[i])
	}
	// PaddleX decodes order on all detections before suppression.
	order, err := readingOrder(queries, relative, successor)
	if err != nil {
		return nil, err
	}
	byScore := make([]int, len(candidates))
	for i := range byScore {
		byScore[i] = i
	}
	slices.SortStableFunc(byScore, func(i, j int) int { return cmp.Compare(candidates[j].score, candidates[i].score) })
	keep := make([]bool, len(candidates))
	for _, i := range byScore {
		keep[i] = true
		a := candidates[i]
		for j, b := range candidates {
			if i == j || !keep[j] {
				continue
			}
			cutoff := float32(0.98)
			if a.label == b.label {
				cutoff = 0.6
			}
			first, second := a.region.BBox, b.region.BBox
			overlap := boxIntersection(first, second)
			if overlap/(boxArea(first)+boxArea(second)-overlap) > cutoff {
				keep[i] = false
				break
			}
		}
	}
	var regions []ocrRegion
	for _, i := range order {
		if keep[i] {
			regions = append(regions, candidates[i].region)
		}
	}
	return regions, nil
}
