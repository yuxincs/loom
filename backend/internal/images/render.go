package images

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/yuxincs/loom/backend/internal/figure"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/problem"
	"golang.org/x/sys/unix"
)

const maxFigureSide = 6400

type imagePageKey struct {
	path string
	page int
}

type imagePage struct {
	once   sync.Once
	users  int
	pixels *image.RGBA
	err    error
}

// Only concurrent requests share a page. After the final crop is encoded,
// even a large page becomes immediately reclaimable.
type imagePages struct {
	mu     sync.Mutex
	active map[imagePageKey]*imagePage
}

func (p *imagePages) figure(path string, g figure.Geometry) ([]byte, error) {
	key := imagePageKey{path, g.Page}
	p.mu.Lock()
	if p.active == nil {
		p.active = make(map[imagePageKey]*imagePage)
	}
	page := p.active[key]
	if page == nil {
		page = new(imagePage)
		p.active[key] = page
	}
	page.users++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		page.users--
		if page.users == 0 {
			delete(p.active, key)
		}
		p.mu.Unlock()
	}()
	page.once.Do(func() { page.pixels, page.err = loadFigurePage(path, g) })
	if page.err != nil {
		return nil, page.err
	}
	var output bytes.Buffer
	err := png.Encode(&output, cropFigure(page.pixels, g))
	return output.Bytes(), err
}

func renderFigurePDF(path string, g figure.Geometry) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	page, side := strconv.Itoa(g.Page), strconv.Itoa(maxFigureSide)
	data, err := exec.CommandContext(ctx, "mutool", "draw", "-q", "-F", "png", "-c", "rgb",
		"-o", "-", "-b", "CropBox", "-r", "144", "-w", side, "-h", side, path, page).Output()
	if !errors.Is(err, exec.ErrNotFound) {
		return data, err
	}
	args := []string{"-singlefile", "-png", "-cropbox", "-f", page, "-l", page}
	if max(g.PageWidth, g.PageHeight) <= maxFigureSide {
		args = append(args, "-r", "144", "-W", side, "-H", side)
	} else {
		args = append(args, "-scale-to", side)
	}
	return exec.CommandContext(ctx, "pdftoppm", append(args, path)...).Output()
}

func loadFigurePage(path string, g figure.Geometry) (*image.RGBA, error) {
	// Imported documents may have incorrect stored MIME types.
	f, err := files.OpenAt(unix.AT_FDCWD, path, false)
	if err != nil {
		return nil, problem.ErrMissing
	}
	defer f.Close()
	var sig [8]byte
	if _, err := io.ReadFull(f, sig[:]); err != nil {
		return nil, problem.ErrMissing
	}
	if bytes.HasPrefix(sig[:], []byte("%PDF-")) {
		data, err := renderFigurePDF(path, g)
		if err != nil || len(data) == 0 {
			return nil, problem.ErrMissing
		}
		im, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		if rgb, ok := im.(*image.RGBA); ok {
			return rgb, nil
		}
		return media.OnWhite(im), nil
	}
	isImage := bytes.HasPrefix(sig[:], []byte("\x89PNG")) || bytes.HasPrefix(sig[:], []byte("\xff\xd8\xff"))
	if g.Page != 1 || !isImage {
		return nil, problem.ErrMissing
	}
	return files.DecodeScanImage(f, 0)
}

var figureWhite = color.RGBA{255, 255, 255, 255}

func sampleFigure(src *image.RGBA, x, y float64) color.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	if x < 0 || y < 0 || x > float64(w-1) || y > float64(h-1) {
		return figureWhite
	}
	return media.Sample(src, x, y)
}

func cropFigure(src *image.RGBA, g figure.Geometry) *image.RGBA {
	left, top := g.BBox[0], g.BBox[1]
	width, height := g.BBox[2]-left, g.BBox[3]-top
	scale := min(1.0, maxFigureSide/float64(max(width, height)))
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	scaled := func(n int) int { return max(1, int(math.Round(float64(n)*scale))) }
	out := image.NewRGBA(image.Rect(0, 0, scaled(width), scaled(height)))
	if g.Angle == 0 && w == g.PageWidth && h == g.PageHeight && scale == 1 {
		draw.Draw(out, out.Bounds(), src, image.Pt(left, top), draw.Src)
	} else {
		// Invert the OCR rotation around the expanded canvas centre. Sample
		// just the requested figure, accounting for scaling in the OCR input.
		sin, cos := math.Sincos(g.Angle * math.Pi / 180)
		cw := math.Ceil(float64(w)*math.Abs(cos) + float64(h)*math.Abs(sin) - 1e-8)
		ch := math.Ceil(float64(h)*math.Abs(cos) + float64(w)*math.Abs(sin) - 1e-8)
		for y := range out.Bounds().Dy() {
			dy := ((float64(top)+(float64(y)+0.5)/scale)/float64(g.PageHeight) - 0.5) * ch
			for x := range out.Bounds().Dx() {
				dx := ((float64(left)+(float64(x)+0.5)/scale)/float64(g.PageWidth) - 0.5) * cw
				sx := float64(w-1)/2 + cos*dx - sin*dy
				sy := float64(h-1)/2 + sin*dx + cos*dy
				out.SetRGBA(x, y, sampleFigure(src, sx, sy))
			}
		}
	}
	if g.Polygon != nil {
		maskFigure(out, g.Polygon, left, top, scale)
	}
	return out
}

// Fill clipped spans with the even-odd rule, including integer boundary pixels.
// Rasterize each edge once. Only one row of intersections is needed at a time.
func maskFigure(out *image.RGBA, polygon [][2]int, left, top int, scale float64) {
	w, h := out.Bounds().Dx(), out.Bounds().Dy()
	points := make([][2]int, len(polygon))
	for i, p := range polygon {
		points[i] = [2]int{int(math.Round(float64(p[0]-left) * scale)), int(math.Round(float64(p[1]-top) * scale))}
	}
	boundary := make([]bool, w*h)
	for i, p := range points {
		q := points[(i+1)%len(points)]
		x0, y0, x1, y1 := p[0], p[1], q[0], q[1]
		dx, dy := float64(x1-x0), float64(y1-y0)
		if math.Abs(dx) > math.Abs(dy) {
			for x := max(min(x0, x1), 0); x <= min(max(x0, x1), w-1); x++ {
				y := int(math.Round(float64(y0) + float64(x-x0)*dy/dx))
				if y >= 0 && y < h {
					boundary[y*w+x] = true
				}
			}
		} else if dy != 0 {
			for y := max(min(y0, y1), 0); y <= min(max(y0, y1), h-1); y++ {
				x := int(math.Round(float64(x0) + float64(y-y0)*dx/dy))
				if x >= 0 && x < w {
					boundary[y*w+x] = true
				}
			}
		}
	}
	var spans []float64
	for y := range h {
		inside := boundary[y*w : (y+1)*w]
		spans = spans[:0]
		for i, p := range points {
			q := points[(i+1)%len(points)]
			x0, y0, x1, y1 := p[0], p[1], q[0], q[1]
			if y >= min(y0, y1) && y < max(y0, y1) {
				spans = append(spans, float64(x0)+float64(y-y0)*float64(x1-x0)/float64(y1-y0))
			}
		}
		slices.Sort(spans)
		for i := 0; i+1 < len(spans); i += 2 {
			start := max(0, int(math.Ceil(spans[i])))
			end := min(w-1, int(math.Floor(spans[i+1])))
			for x := start; x <= end; x++ {
				inside[x] = true
			}
		}
		for x, keep := range inside {
			if !keep {
				out.SetRGBA(x, y, figureWhite)
			}
		}
	}
}
