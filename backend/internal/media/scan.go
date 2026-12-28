package media

import (
	"image"
	"image/color"
	"math"
)

// Rotate applies clockwise corrections in image coordinates. Quarter turns are exact
// pixel permutations. Only the final, small deskew requires interpolation.
func Rotate(src image.Image, clockwise int, deskew float64) *image.RGBA {
	in := OnWhite(src)
	if clockwise != 0 {
		w, h := in.Rect.Dx(), in.Rect.Dy()
		size := in.Rect
		if clockwise == 90 || clockwise == 270 {
			size = image.Rect(0, 0, h, w)
		}
		out := image.NewRGBA(size)
		for y := range h {
			for x := range w {
				p := in.RGBAAt(x, y)
				switch clockwise {
				case 90:
					out.SetRGBA(h-1-y, x, p)
				case 180:
					out.SetRGBA(w-1-x, h-1-y, p)
				case 270:
					out.SetRGBA(y, w-1-x, p)
				default:
					out.SetRGBA(x, y, p)
				}
			}
		}
		in = out
	}
	if deskew == 0 {
		return in
	}
	s, c := math.Sincos(deskew * math.Pi / 180)
	w, h := float64(in.Rect.Dx()), float64(in.Rect.Dy())
	width := math.Ceil(w*math.Abs(c) + h*math.Abs(s))
	height := math.Ceil(h*math.Abs(c) + w*math.Abs(s))
	out := image.NewRGBA(image.Rect(0, 0, int(width), int(height)))
	// Transform destination pixel centers back to the source. Forward
	// projection would leave holes between strokes.
	for y := range int(height) {
		dy := float64(y) + 0.5 - height/2
		for x := range int(width) {
			dx := float64(x) + 0.5 - width/2
			sx, sy := w/2+c*dx+s*dy, h/2-s*dx+c*dy
			p := color.RGBA{255, 255, 255, 255}
			if sx >= 0 && sx < w && sy >= 0 && sy < h {
				p = Sample(in, sx-0.5, sy-0.5)
			}
			out.SetRGBA(x, y, p)
		}
	}
	return out
}

// Sample interpolates pixels on an opaque, zero-origin image, clamping to its edges.
func Sample(src *image.RGBA, x, y float64) color.RGBA {
	xmax, ymax := src.Rect.Dx()-1, src.Rect.Dy()-1
	x, y = max(0, min(x, float64(xmax))), max(0, min(y, float64(ymax)))
	x0, y0 := int(x), int(y)
	x1, y1 := min(x0+1, xmax), min(y0+1, ymax)
	a, b := src.RGBAAt(x0, y0), src.RGBAAt(x1, y0)
	c, d := src.RGBAAt(x0, y1), src.RGBAAt(x1, y1)
	u, v := x-float64(x0), y-float64(y0)
	mix := func(a, b, c, d uint8) uint8 {
		top := float64(a)*(1-u) + float64(b)*u
		bottom := float64(c)*(1-u) + float64(d)*u
		return uint8(top*(1-v) + bottom*v + 0.5)
	}
	return color.RGBA{mix(a.R, b.R, c.R, d.R), mix(a.G, b.G, c.G, d.G), mix(a.B, b.B, c.B, d.B), 255}
}
