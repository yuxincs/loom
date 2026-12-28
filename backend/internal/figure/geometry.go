// Package figure validates image references and their coordinates on OCR pages.
package figure

import (
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
)

// The Markdown source is an opaque key. Only the document's database entry
// supplies file hashes or coordinates that the server may render.
type Geometry struct {
	Page       int      `json:"page"`
	BBox       [4]int   `json:"bbox"`
	PageWidth  int      `json:"page_width"`
	PageHeight int      `json:"page_height"`
	Angle      float64  `json:"angle"`
	Polygon    [][2]int `json:"polygon,omitempty"`
}

// Valid checks the page number, bounding box and optional mask before rendering
// or persisting a crop, including after a page offset has been applied.
func (g Geometry) Valid() bool {
	b := g.BBox
	if g.Page < 1 || g.Page > math.MaxUint32 || !(math.Abs(g.Angle) <= 360) ||
		b[0] < 0 || b[0] >= b[2] || b[2] > g.PageWidth || g.PageWidth > 100000 ||
		b[1] < 0 || b[1] >= b[3] || b[3] > g.PageHeight || g.PageHeight > 100000 {
		return false
	}
	if g.Polygon != nil && (len(g.Polygon) < 3 || len(g.Polygon) > 4096) {
		return false
	}
	for _, point := range g.Polygon {
		for _, n := range point {
			if n < -200000 || n > 200000 {
				return false
			}
		}
	}
	return true
}

func (g *Geometry) UnmarshalJSON(data []byte) error {
	return g.decode(data, false)
}

// ImportGeometry also accepts empty polygons from legacy exports.
func ImportGeometry(data []byte) (Geometry, error) {
	var g Geometry
	err := g.decode(data, true)
	return g, err
}

func (g *Geometry) decode(data []byte, importing bool) error {
	// Decoding straight into arrays would silently truncate or pad malformed
	// coordinates. Require the same shape for live, imported and legacy images.
	var raw struct {
		Page       int      `json:"page"`
		BBox       []*int   `json:"bbox"`
		PageWidth  int      `json:"page_width"`
		PageHeight int      `json:"page_height"`
		Angle      *float64 `json:"angle"`
		Polygon    [][]*int `json:"polygon"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	invalid := errors.New("invalid image geometry")
	if len(raw.BBox) != 4 || raw.Angle == nil || len(raw.Polygon) > 4096 {
		return invalid
	}
	*g = Geometry{Page: raw.Page, PageWidth: raw.PageWidth, PageHeight: raw.PageHeight, Angle: *raw.Angle}
	for i, n := range raw.BBox {
		if n == nil {
			return invalid
		}
		g.BBox[i] = *n
	}
	if raw.Polygon != nil && (!importing || len(raw.Polygon) > 0) {
		g.Polygon = make([][2]int, len(raw.Polygon))
		for i, point := range raw.Polygon {
			if len(point) != 2 || point[0] == nil || point[1] == nil {
				return invalid
			}
			g.Polygon[i] = [2]int{*point[0], *point[1]}
		}
	}
	if !g.Valid() {
		return invalid
	}
	return nil
}

type Crop struct {
	Src      string
	SHA256   string
	Geometry Geometry
}

func Recognized(src, hash string, page int, bbox [4]int, size [2]int, angle float64) (Crop, error) {
	g := Geometry{Page: page, BBox: bbox, PageWidth: size[0], PageHeight: size[1], Angle: angle}
	if !g.Valid() {
		return Crop{}, errors.New("invalid recognized figure geometry")
	}
	return Crop{src, hash, g}, nil
}

func Parse(markdown string, images map[string]json.RawMessage) []Crop {
	var crops []Crop
	for src, data := range images {
		var g Geometry
		if len(src) <= 256 && strings.HasPrefix(src, "imgs/") && strings.HasSuffix(src, ".png") &&
			!strings.Contains(src, "..") && strings.Contains(markdown, src) && json.Unmarshal(data, &g) == nil {
			crops = append(crops, Crop{Src: src, Geometry: g})
		}
	}
	sort.Slice(crops, func(i, j int) bool { return crops[i].Src < crops[j].Src })
	return crops
}

func ValidHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for _, c := range hash {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
