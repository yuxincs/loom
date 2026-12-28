//go:build loomfixtures

package ocr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/yuxincs/loom/backend/internal/inference"
	"github.com/yuxincs/loom/backend/internal/media"
	"github.com/yuxincs/loom/backend/internal/pages"
)

// Engine replays the isolated test harness's OCR fixtures.
type Engine struct{}

func (*Engine) Close() {}

// ValidateFixtures requires the disposable library and loopback-only test harness.
func ValidateFixtures(dir string) error {
	invalid := errors.New("fixtures require the isolated backend test harness")
	root, err := filepath.EvalSymlinks(os.Getenv("LOOM_FIXTURE_DIR"))
	if err != nil || os.Getenv("LOOM_FIXTURE_DIR") == "" {
		return invalid
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return invalid
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return invalid
	}
	f, err := os.Stat(filepath.Join(root, ".test-only"))
	if err != nil || !f.Mode().IsRegular() || os.Getenv("LOOM_INFERENCE_URL") == "" && os.Getenv("LOOM_AI_URL") == "" {
		return invalid
	}
	if addr, ok := os.LookupEnv("LOOM_HTTPS_BIND"); ok {
		bind, err := netip.ParseAddrPort(addr)
		if err != nil || !bind.Addr().IsLoopback() {
			return errors.New("test TLS must be loopback")
		}
	}
	return nil
}

type ocrFixture struct {
	Markdown    string            `json:"markdown"`
	Pages       int               `json:"pages"`
	Ranges      []pages.Range     `json:"page_ranges"`
	Corrections pages.Corrections `json:"page_corrections"`
	Figures     []struct {
		Page  int    `json:"page"`
		Order int    `json:"order"`
		PNG   []byte `json:"png"`
	} `json:"figures"`
	Block       bool `json:"block"`
	Recognition *struct {
		Regions []ocrRegion `json:"regions"`
		Order   *struct {
			Queries   []int64      `json:"queries"`
			Relative  [][3]float32 `json:"relative"`
			Successor [][3]float32 `json:"successor"`
		} `json:"order"`
	} `json:"recognition"`
}

func (*Engine) extract(ctx context.Context, c *inference.Client, data []byte, count int, out *extraction) error {
	manifest, err := os.ReadFile(filepath.Join(os.Getenv("LOOM_FIXTURE_DIR"), "fixtures.json"))
	if err != nil {
		return err
	}
	var records map[string]json.RawMessage
	if err = json.Unmarshal(manifest, &records); err != nil {
		return err
	}
	raw := records[fmt.Sprintf("%x", sha256.Sum256(data))]
	if raw == nil && out.pdf {
		// Split PDFs have fresh file IDs. Check the actual page count
		// instead of expecting deterministic serialization.
		info, err := media.PDFInfo(ctx, data, "-")
		if err != nil || media.ParsePageCount(info) != count {
			return ErrRejected
		}
		raw = records[fmt.Sprintf("pdf:%d", count)]
	}
	if raw == nil {
		return ErrRejected
	}
	var f ocrFixture
	if err = json.Unmarshal(raw, &f); err != nil {
		return err
	}
	if f.Pages < 1 || f.Pages > 100 {
		return ErrRejected
	}
	if f.Recognition != nil {
		if out.pdf || f.Pages != 1 {
			return errors.New("invalid layout fixture")
		}
		page, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return err
		}
		regions, err := f.orderedRegions()
		if err != nil {
			return err
		}
		return (ocrPage{number: 1, pixels: media.OnWhite(page), regions: regions}).appendTo(ctx, c, out)
	}
	out.Corrections = f.Corrections
	out.Ranges.Push(&out.Markdown, f.Markdown, "\n\n")
	if f.Ranges != nil {
		out.Ranges = f.Ranges
	} else {
		for i := 1; i < f.Pages; i++ {
			out.Ranges.Push(&out.Markdown, "", "\n\n")
		}
	}
	for _, fig := range f.Figures {
		if _, err := out.figure(fig.Page, fig.Order, [4]int{0, 0, 120, 80}, [2]int{1200, 1600}, fig.PNG); err != nil {
			return err
		}
	}
	if f.Block {
		return c.Pause(ctx)
	}
	return nil
}

func (f ocrFixture) orderedRegions() ([]ocrRegion, error) {
	r, order := f.Recognition.Regions, f.Recognition.Order
	if order == nil {
		return r, nil
	}
	invalid := errors.New("invalid layout order fixture")
	if len(order.Queries) != len(r) {
		return nil, invalid
	}
	matrix := func(entries [][3]float32) ([]float32, error) {
		grid := make([]float32, layoutQueries*layoutQueries)
		for _, entry := range entries {
			i, j := int(entry[0]), int(entry[1])
			if i < 0 || i >= layoutQueries || j < 0 || j >= layoutQueries {
				return nil, invalid
			}
			grid[i*layoutQueries+j] = entry[2]
		}
		return grid, nil
	}
	rel, err := matrix(order.Relative)
	if err != nil {
		return nil, err
	}
	next, err := matrix(order.Successor)
	if err != nil {
		return nil, err
	}
	indices, err := readingOrder(order.Queries, rel, next)
	if err != nil {
		return nil, err
	}
	result := make([]ocrRegion, len(r))
	for i, j := range indices {
		result[i] = r[j]
	}
	return result, nil
}
