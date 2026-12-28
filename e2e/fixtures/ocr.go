package fixtures

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/draw"
	"image/png"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yuxincs/loom/e2e/internal/check"
)

// Attempt specifies one request to the deterministic OCR provider.
// A nil output simulates provider failure. Multiple attempts may use the
// same crop, but retries on that crop must follow their script in order.
type Attempt struct {
	Prompt                       string
	Bounds                       [4]int
	Output                       *string
	Truncated, Extended, Looping bool
	Ambiguous                    bool
	Barrier                      *Barrier
}

type Barrier struct {
	mu    sync.Mutex
	n     int
	ready chan struct{}
}

func NewBarrier(n int) *Barrier { return &Barrier{n: n, ready: make(chan struct{})} }
func (b *Barrier) arrive() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n--
	if b.n == 0 {
		close(b.ready)
	}
	return b.ready
}

type Script struct {
	mu    sync.Mutex
	page  image.Image
	calls []Attempt
	err   error
}

func (s *Script) Expect(page image.Image, calls []Attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.page = page
	s.calls = slices.Clone(calls)
	s.err = nil
}

func (s *Script) Verify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	check.That(s.err == nil, "OCR wire error: %v", s.err)
	check.That(len(s.calls) == 0, "missing %d OCR requests", len(s.calls))
}

func rgba(img image.Image) *image.RGBA {
	p := image.NewRGBA(img.Bounds())
	draw.Draw(p, p.Bounds(), img, img.Bounds().Min, draw.Src)
	return p
}

func (a Attempt) matches(crop *image.RGBA, page image.Image) bool {
	b := a.Bounds
	rect := image.Rect(b[0], b[1], b[2], b[3])
	padding := 0
	if a.Looping {
		padding = 16
	}
	if crop.Bounds().Dx() != rect.Dx()+2*padding || crop.Bounds().Dy() != rect.Dy()+2*padding {
		return false
	}
	expected := image.NewRGBA(crop.Bounds())
	draw.Draw(expected, expected.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(expected, expected.Bounds().Inset(padding), page, rect.Min, draw.Src)
	return bytes.Equal(crop.Pix, expected.Pix)
}

func (s *Script) take(body Object) Attempt {
	messages := check.Rows(body["messages"])
	check.That(len(messages) == 1 && messages[0]["role"] == "user", "invalid OCR messages")
	content := check.Rows(messages[0]["content"])
	check.That(len(content) == 2 && content[0]["type"] == "image_url" && content[1]["type"] == "text", "invalid OCR content")
	url := check.String(check.Obj(content[0]["image_url"])["url"])
	data, ok := strings.CutPrefix(url, "data:image/png;base64,")
	check.That(ok, "expected PNG data URL")
	pixels := rgba(check.Must(png.Decode(bytes.NewReader(check.Must(base64.StdEncoding.DecodeString(data))))))
	i := slices.IndexFunc(s.calls, func(a Attempt) bool { return a.matches(pixels, s.page) })
	check.That(i >= 0, "unexpected OCR crop %v", pixels.Bounds())
	a := s.calls[i]
	s.calls = slices.Delete(s.calls, i, i+1)
	check.Expect(content[1]["text"], a.Prompt, "OCR prompt")
	tokens := 8192
	if a.Extended {
		tokens *= 2
	}
	check.Expect(body["max_tokens"], tokens, "OCR token limit")
	check.Expect(body["temperature"], 0, "OCR temperature")
	penalty, _ := body["frequency_penalty"].(float64)
	expected := 0.0
	if a.Looping {
		expected = 0.8
	}
	check.Expect(penalty, expected, "OCR frequency penalty")
	return a
}

func (s *Script) respond(ctx context.Context, body Object) (Object, int) {
	var a Attempt
	s.mu.Lock()
	err := check.Catch(func() { a = s.take(body) })
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
	if err != nil {
		return nil, 400
	}
	if a.Barrier != nil {
		select {
		case <-a.Barrier.arrive():
		case <-ctx.Done():
			return nil, 408
		case <-time.After(3 * time.Second):
			return nil, 504
		}
	}
	if a.Output == nil {
		return nil, 500
	}
	reason := "stop"
	if a.Truncated {
		reason = "length"
	}
	out := completion(*a.Output, reason)
	if a.Ambiguous {
		choice := out["choices"].([]Object)[0]
		out["choices"] = []Object{choice, choice}
	}
	out["model"] = body["model"]
	return out, 200
}
