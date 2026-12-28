//go:build !loomfixtures

package main

import (
	"image"
	"math"
	"slices"
)

// Downsample by averaging each block before computing intensity. This
// avoids losing thin strokes when the original scan is much larger.
func reducedGray(page *image.RGBA, w, h int) []uint8 {
	width, height := page.Rect.Dx(), page.Rect.Dy()
	gray := make([]uint8, w*h)
	for y := range h {
		top, bottom := (y*height+h-1)/h, ((y+1)*height+h-1)/h
		for x := range w {
			left, right := (x*width+w-1)/w, ((x+1)*width+w-1)/w
			n := (right - left) * (bottom - top)
			r, g, b := n/2, n/2, n/2
			for j := top; j < bottom; j++ {
				for i := left; i < right; i++ {
					p := page.RGBAAt(i, j)
					r, g, b = r+int(p.R), g+int(p.G), b+int(p.B)
				}
			}
			gray[y*w+x] = uint8((r/n + 2*(g/n) + b/n) / 4)
		}
	}
	return gray
}

type scanEdges struct {
	columns [][]int
	height  int
}

func findScanEdges(page *image.RGBA) *scanEdges {
	w, h := page.Rect.Dx(), page.Rect.Dy()
	if w < 200 || h < 160 || max(w, h)/min(w, h) > 6 {
		return nil
	}
	scale := min(1000/float64(w), 1500/float64(h), 1)
	w, h = int(math.Round(float64(w)*scale)), int(math.Round(float64(h)*scale))
	gray := reducedGray(page, w, h)
	// Estimate the paper level in each tile. Dark scanner beds, photos
	// and shadows should not overwhelm text strokes in lighter patches.
	const tile = 32
	stride := (w + tile - 1) / tile
	cutoff := make([]uint8, stride*((h+tile-1)/tile))
	for y := 0; y < h; y += tile {
		for x := 0; x < w; x += tile {
			light, count := 0, 0
			for j := y; j < min(y+tile, h); j++ {
				for _, v := range gray[j*w+x : j*w+min(x+tile, w)] {
					if v >= 160 {
						light += int(v)
						count++
					}
				}
			}
			if count >= tile*tile/2 {
				cutoff[y/tile*stride+x/tile] = uint8(min(light/count-50, 190))
			}
		}
	}
	// Ignore borders and keep upper and lower edges of strokes separate.
	// The largest tested shift, tan(5°) × width, is below width / 10.
	pad := w/10 + 2
	e := &scanEdges{height: h + 2*pad}
	count, occupied := 0, 0
	for x := w / 40; x < w-w/40; x++ {
		var column []int
		known, previous := false, false
		for y := h / 40; y < h-h/40; y++ {
			threshold := cutoff[y/tile*stride+x/tile]
			if threshold == 0 {
				known = false
				continue
			}
			dark := gray[y*w+x] < threshold
			if known && dark != previous {
				row := y + pad
				if !dark {
					row += e.height
				}
				column = append(column, row)
			}
			previous, known = dark, true
		}
		if len(column) > 0 {
			occupied++
		}
		count += len(column)
		if count > 120000 {
			return nil
		}
		e.columns = append(e.columns, column)
	}
	if count < 450 || occupied < w/5 {
		return nil
	}
	return e
}

// Sweep a vertical offset per column instead of rotating the entire scan
// for each angle. Count pairs of aligned edges in the projected rows.
func (e *scanEdges) score(angle int, rows []int64) int64 {
	clear(rows)
	slope := math.Tan(float64(angle) * math.Pi / 3600)
	for x, col := range e.columns {
		shift := int(math.Round(slope * float64(x)))
		for _, y := range col {
			rows[y+shift]++
		}
	}
	var score int64
	for _, v := range rows {
		score += v * v
	}
	return score
}

func (e *scanEdges) multipleLines(angle int, rows []int64) bool {
	e.score(angle, rows)
	// Require evidence outside the strongest strip. A single sloping
	// rule can otherwise produce a very sharp peak.
	band := (e.height + 23) / 24
	var total, prev, strongest int64
	for start := 0; start < e.height; start += band {
		var energy int64
		for y := start; y < min(start+band, e.height); y++ {
			a, b := rows[y], rows[y+e.height]
			energy += a*(a-1) + b*(b-1)
		}
		total += energy
		strongest = max(strongest, prev+energy)
		prev = energy
	}
	return strongest*5 < total*4
}

// Coarse samples are 0.25° apart. Refine to 0.05° only near the peak.
func estimateDeskew(page *image.RGBA) float64 {
	e := findScanEdges(page)
	if e == nil {
		return 0
	}
	const limit, step = 100, 5
	rows := make([]int64, 2*e.height)
	var sweep []int64
	var peak int64
	coarse := 0
	for a := -limit; a <= limit; a += step {
		score := e.score(a, rows)
		sweep = append(sweep, score)
		if score >= peak {
			peak, coarse = score, a
		}
	}
	level := sweep[len(sweep)/2]
	slices.Sort(sweep)
	median := sweep[len(sweep)/2]
	angle := coarse
	for a := max(-limit, coarse-step+1); a <= min(limit, coarse+step-1); a++ {
		if score := e.score(a, rows); score >= peak {
			peak, angle = score, a
		}
	}
	if angle > -step && angle < step || angle == -limit || angle == limit ||
		peak*10 < median*14 || peak*10 < level*11 || !e.multipleLines(angle, rows) {
		return 0
	}
	return float64(angle) / 20
}
