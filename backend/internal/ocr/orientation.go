//go:build !loomfixtures

package ocr

import (
	"context"
	"errors"
	"image"
	"math"

	ort "github.com/microsoft/onnxruntime/go/onnxruntime"
	"github.com/yuxincs/loom/backend/internal/media"
)

const orientationSide = 224

// PP-LCNet uses the middle 224 pixels after scaling the shorter side to
// 256. Sample only those pixels so unusually long receipts stay bounded.
// A nonnegative heading selects the expected header edge for confirmation.
func orientationInput(page *image.RGBA, heading int) []float32 {
	const side = orientationSide
	w, h := page.Rect.Dx(), page.Rect.Dy()
	scale := 256 / float64(min(w, h))
	axis := func(size, leading, trailing int) [side]float64 {
		resized := int(math.RoundToEven(float64(size) * scale))
		start := (resized - side) / 2
		switch heading {
		case leading:
			start = 0
		case trailing:
			start = resized - side
		}
		var coords [side]float64
		for i := range coords {
			coords[i] = float64(float32(size)*(float32(start+i)+0.5)/float32(resized) - 0.5)
		}
		return coords
	}
	xs, ys := axis(w, 3, 1), axis(h, 0, 2)
	mean := [3]float32{0.485, 0.456, 0.406}
	std := [3]float32{0.229, 0.224, 0.225}
	chw := make([]float32, 3*side*side)
	var above [side]int
	edges := 0
	for y, v := range ys {
		left := 0
		for x, u := range xs {
			p := media.Sample(page, u, v)
			luma := (2126*int(p.R) + 7152*int(p.G) + 722*int(p.B)) / 10000
			if x > 0 && math.Abs(float64(luma-left)) >= 32 || y > 0 && math.Abs(float64(luma-above[x])) >= 32 {
				edges++
			}
			left, above[x] = luma, luma
			for c, channel := range [3]uint8{p.R, p.G, p.B} {
				chw[(c*side+y)*side+x] = (float32(channel)/255 - mean[c]) / std[c]
			}
		}
	}
	// Flat paper and dust may have high confidence but no orientation.
	if edges < 128 {
		return nil
	}
	return chw
}

func orientationScores(ctx context.Context, session *ort.Session, values []float32) ([4]float32, error) {
	var scores [4]float32
	invalid := errors.New("unexpected PP-LCNet orientation scores")
	fields := session.Inputs()
	if len(fields) != 1 {
		return scores, invalid
	}
	outputs, err := predictScan(ctx, session, modelInput{fields[0].Name, []int64{1, 3, orientationSide, orientationSide}, values})
	if err != nil {
		return scores, err
	}
	defer closeTensors(outputs)
	if len(outputs) == 0 {
		return scores, invalid
	}
	data, err := ort.TensorData[float32](outputs[0])
	if err != nil || len(data) != 4 {
		return scores, invalid
	}
	// The graph already includes softmax.
	for i, p := range data {
		if !(p >= 0 && p <= 1) {
			return scores, invalid
		}
		scores[i] = p
	}
	return scores, nil
}

func classifyOrientation(ctx context.Context, session *ort.Session, page *image.RGBA) (int, float64, error) {
	input := orientationInput(page, -1)
	if input == nil {
		return 0, 0, nil
	}
	scores, err := orientationScores(ctx, session, input)
	if err != nil {
		return 0, 0, err
	}
	// PaddleX applies the label counterclockwise.
	turns := [4]int{0, 270, 180, 90}
	confidence := func(p float32) float64 { return max(0.9, float64(p)) }
	for i, p := range scores {
		if p >= 0.9 {
			return turns[i], confidence(p), nil
		}
	}
	// A table may have few words at its center. When only the axis is
	// clear, require an independent confirmation from a likely header.
	var candidates []int
	if scores[1]+scores[3] >= 0.9 {
		candidates = []int{1, 3}
		if scores[3] > scores[1] {
			candidates = []int{3, 1}
		}
	} else if scores[2] > 0.5 {
		candidates = []int{2}
	}
	for _, i := range candidates {
		heading := orientationInput(page, i)
		if heading == nil {
			continue
		}
		p, err := orientationScores(ctx, session, heading)
		if err != nil {
			return 0, 0, err
		}
		if p[i] >= 0.9 {
			return turns[i], confidence(p[i]), nil
		}
	}
	return 0, float64(scores[0]), nil
}
