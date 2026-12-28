package ocr

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/draw"
	"image/png"
	"strings"
	"sync"

	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/pages"
)

const regionTokens = 8192
const scanPixels = 40_000_000

type ocrPage struct {
	number     int
	pixels     *image.RGBA
	regions    []ocrRegion
	correction *pages.Correction
}

type recognizedBlock struct {
	text   string
	figure []byte
	err    error
}

// Bound both HTTP calls and unconsumed PNGs. Even when later calls return
// first, emit Markdown and assign figure IDs in reading order.
func (p ocrPage) appendTo(ctx context.Context, c *inference.Client, e *extraction) error {
	w, h := p.pixels.Rect.Dx(), p.pixels.Rect.Dy()
	if p.correction != nil {
		e.Corrections = append(e.Corrections, *p.correction)
	}
	for _, r := range p.regions {
		b := r.BBox
		if b[0] < 0 || b[0] >= b[2] || b[2] > w || b[1] < 0 || b[1] >= b[3] || b[3] > h {
			return errors.New("invalid OCR region")
		}
	}
	p.regions = filterOverlaps(p.regions, w, h)
	// A missed layout can still have text. A page containing only ignored
	// margins must remain blank.
	fallback := len(p.regions) == 0
	if fallback {
		p.regions = []ocrRegion{{"text", [4]int{0, 0, w, h}}}
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	pending := make([]chan recognizedBlock, len(p.regions))
	next, active := 0, 0
	var blocks []string
	for i, r := range p.regions {
		if r.Kind == "ignore" {
			continue
		}
		for next < len(p.regions) && active < max(1, c.OCRConcurrency()) {
			j := next
			next++
			if p.regions[j].Kind == "ignore" {
				continue
			}
			active++
			pending[j] = make(chan recognizedBlock, 1)
			wg.Go(func() {
				text, png, err := readRegion(ctx, c, p.pixels, p.regions[j], fallback)
				pending[j] <- recognizedBlock{text, png, err}
			})
		}
		block := <-pending[i]
		active--
		if block.err != nil {
			return block.err
		}
		if block.figure != nil {
			src, err := e.figure(p.number, i, r.BBox, [2]int{w, h}, block.figure)
			if err != nil {
				return err
			}
			block.text = "![image](" + src + ")"
		}
		if block.text != "" {
			blocks = append(blocks, block.text)
		}
	}
	e.Ranges.Push(&e.Markdown, strings.Join(blocks, "\n\n"), "\n\n")
	return ctx.Err()
}

type scanCrop struct {
	page *image.RGBA
	rect image.Rectangle
}

func (s scanCrop) png(pad bool) ([]byte, error) {
	src := s.page.SubImage(s.rect)
	w, h := s.rect.Dx(), s.rect.Dy()
	if pad && int64(w+32)*int64(h+32) <= scanPixels {
		canvas := image.NewRGBA(image.Rect(0, 0, w+32, h+32))
		draw.Draw(canvas, canvas.Rect, image.White, image.Point{}, draw.Src)
		draw.Draw(canvas, image.Rect(16, 16, w+16, h+16), src, s.rect.Min, draw.Src)
		src = canvas
	}
	var buf bytes.Buffer
	err := png.Encode(&buf, src)
	return buf.Bytes(), err
}

func (s scanCrop) clearRow(y int, threshold uint8) bool {
	for x := s.rect.Min.X; x < s.rect.Max.X; x++ {
		p := s.page.RGBAAt(x, y)
		if p.R < threshold || p.G < threshold || p.B < threshold {
			return false
		}
	}
	return true
}

// Require whitespace on both sides of a split close to the midpoint.
func (s scanCrop) split() (scanCrop, scanCrop, bool) {
	h := s.rect.Dy()
	if h >= 128 {
		mid := s.rect.Min.Y + h/2
		for d := 0; d <= h/6; d++ {
			for _, y := range [2]int{mid - d, mid + d} {
				if s.clearRow(y-1, 220) && s.clearRow(y, 220) && s.clearRow(y+1, 220) {
					top, bottom := s, s
					top.rect.Max.Y, bottom.rect.Min.Y = y, y
					return top, bottom, true
				}
			}
		}
	}
	return scanCrop{}, scanCrop{}, false
}

func (s scanCrop) blank() bool {
	for y := s.rect.Min.Y; y < s.rect.Max.Y; y++ {
		if !s.clearRow(y, 255) {
			return false
		}
	}
	return true
}

func readRegion(ctx context.Context, c *inference.Client, page *image.RGBA, r ocrRegion, fallback bool) (string, []byte, error) {
	b := r.BBox
	crop := scanCrop{page, image.Rect(b[0], b[1], b[2], b[3])}
	var prompt string
	switch r.Kind {
	case "figure":
		data, err := crop.png(false)
		return "", data, err
	case "table":
		prompt = "Table Recognition:"
	case "chart":
		prompt = "Chart to Table:"
	case "formula", "inline_formula":
		prompt = "Formula Recognition:"
	case "seal":
		prompt = "Seal Recognition:"
	case "text", "heading", "paragraph", "caption":
	default:
		return "", nil, errors.New("unknown OCR region")
	}
	if prompt != "" {
		data, err := crop.png(false)
		if err != nil {
			return "", nil, err
		}
		out, truncated, err := c.RecognizeRegion(ctx, data, prompt, regionTokens, false)
		if ocrUnavailable(err) {
			return "", nil, err
		}
		raw := strings.TrimSpace(out)
		if err == nil && !truncated && raw != "" {
			text, valid := raw, true
			switch {
			case (r.Kind == "table" || r.Kind == "chart") && strings.HasPrefix(raw, "<otsl>"):
				text, valid = otslTable(raw)
			case r.Kind == "table" && !strings.HasPrefix(raw, "|"):
				valid = false
			case r.Kind == "formula" && !strings.HasPrefix(raw, "$$"):
				text = "$$\n" + raw + "\n$$"
			case r.Kind == "inline_formula" && !strings.HasPrefix(raw, "$"):
				text = "$" + raw + "$"
			}
			if valid {
				return text, nil, nil
			}
		}
		// Retry only the failed specialist region as plain text.
	}
	text, err := readRegionText(ctx, c, crop, fallback)
	if err != nil {
		return "", nil, err
	}
	switch {
	case r.Kind == "heading" && !strings.HasPrefix(text, "#"):
		text = "# " + text
	case r.Kind == "paragraph" && !strings.HasPrefix(text, "#"):
		text = "## " + text
	case r.Kind == "caption":
		text = "*" + text + "*"
	}
	return text, nil, nil
}

// The durable worker handles outages. Smaller image crops cannot fix
// authentication failures or a missing endpoint.
func ocrUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var p *inference.Error
	if !errors.As(err, &p) {
		return false
	}
	if p.Kind == "timeout" || p.Kind == "connect" {
		return true
	}
	switch p.Status {
	case 401, 403, 404, 429, 503:
		return true
	}
	return false
}

func readRegionText(ctx context.Context, c *inference.Client, crop scanCrop, fallback bool) (string, error) {
	const prompt = "Text Recognition:"
	type strip struct {
		scanCrop
		depth int
	}
	pending := []strip{{crop, 0}}
	var blocks []string
	for len(pending) > 0 {
		s := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if s.depth > 0 && s.blank() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		data, err := s.png(false)
		if err != nil {
			return "", err
		}
		out, truncated, err := c.RecognizeRegion(ctx, data, prompt, regionTokens, false)
		if err == nil && !truncated {
			text := strings.TrimSpace(out)
			if text == "" && (!fallback || s.depth != 0) {
				return "", errors.New("empty OCR region")
			}
			blocks = append(blocks, text)
			continue
		}
		if ocrUnavailable(err) {
			return "", err
		}
		// Split into at most four strips and read top to bottom.
		if s.depth < 2 {
			if top, bottom, ok := s.split(); ok {
				pending = append(pending, strip{bottom, s.depth + 1}, strip{top, s.depth + 1})
				continue
			}
		}
		thin := min(s.rect.Dx(), s.rect.Dy()) < 128
		tokens, loop := regionTokens, false
		if err == nil {
			tokens *= 2
			loop = loopingTail(out)
		} else if !thin || s.depth >= 2 {
			return "", err
		}
		if thin || loop {
			data, err = s.png(true)
			if err != nil {
				return "", err
			}
		}
		out, truncated, err = c.RecognizeRegion(ctx, data, prompt, tokens, loop)
		if err != nil {
			return "", err
		}
		if truncated || strings.TrimSpace(out) == "" {
			return "", errors.New("incomplete OCR retry")
		}
		if loop && stillRepeating(out) {
			return "", errors.New("OCR retry still repeating")
		}
		blocks = append(blocks, strings.TrimSpace(out))
	}
	if len(blocks) == 0 {
		return "", errors.New("empty OCR retry")
	}
	return strings.Join(blocks, "\n\n"), nil
}

func loopingTail(s string) bool {
	if len(s) < 1024 {
		return false
	}
	tail := s[len(s)-1024:]
	for period := 1; period <= 256; period++ {
		if tail[period:] == tail[:len(tail)-period] {
			return true
		}
	}
	return false
}

// Legitimate forms repeat rows. Only check for this after a known loop.
func stillRepeating(text string) bool {
	counts := make(map[string]int)
	lines, peak := 0, 0
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines++
		if len(line) >= 24 {
			counts[line]++
			peak = max(peak, counts[line])
		}
	}
	return peak >= 16 && peak*3 >= lines
}
