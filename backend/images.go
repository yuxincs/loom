package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// The Markdown source is an opaque key. Only the document's database entry
// supplies file hashes or coordinates that the server may render.
type imageGeometry struct {
	Page       int      `json:"page"`
	BBox       [4]int   `json:"bbox"`
	PageWidth  int      `json:"page_width"`
	PageHeight int      `json:"page_height"`
	Angle      float64  `json:"angle"`
	Polygon    [][2]int `json:"polygon,omitempty"`
}

func (g imageGeometry) valid() bool {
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

func (g *imageGeometry) UnmarshalJSON(data []byte) error {
	return g.decode(data, false)
}

func (g *imageGeometry) decode(data []byte, importing bool) error {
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
	*g = imageGeometry{Page: raw.Page, PageWidth: raw.PageWidth, PageHeight: raw.PageHeight, Angle: *raw.Angle}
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
	if !g.valid() {
		return invalid
	}
	return nil
}

type imageCrop struct {
	Src      string
	SHA256   string
	Geometry imageGeometry
}

func recognizedCrop(src, hash string, page int, bbox [4]int, size [2]int, angle float64) (imageCrop, error) {
	g := imageGeometry{Page: page, BBox: bbox, PageWidth: size[0], PageHeight: size[1], Angle: angle}
	if !g.valid() {
		return imageCrop{}, errors.New("invalid recognized figure geometry")
	}
	return imageCrop{src, hash, g}, nil
}

func parseCrops(markdown string, images map[string]json.RawMessage) []imageCrop {
	var crops []imageCrop
	for src, data := range images {
		var g imageGeometry
		if len(src) <= 256 && strings.HasPrefix(src, "imgs/") && strings.HasSuffix(src, ".png") &&
			!strings.Contains(src, "..") && strings.Contains(markdown, src) && json.Unmarshal(data, &g) == nil {
			crops = append(crops, imageCrop{Src: src, Geometry: g})
		}
	}
	sort.Slice(crops, func(i, j int) bool { return crops[i].Src < crops[j].Src })
	return crops
}

func insertImages(tx *sql.Tx, id int64, stagePage *int, crops []imageCrop) error {
	if len(crops) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(`INSERT INTO document_images(document_id,stage_page,src,geometry,sha256)
		VALUES(?,?,?,?,nullif(?,''))`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, crop := range crops {
		if stagePage != nil {
			crop.Geometry.Page += *stagePage
		}
		if !crop.Geometry.valid() {
			return errors.New("invalid page offset")
		}
		g, err := json.Marshal(crop.Geometry)
		if err != nil {
			return err
		}
		if _, err = stmt.Exec(id, stagePage, crop.Src, string(g), crop.SHA256); err != nil {
			return err
		}
	}
	return nil
}

func publishImages(tx *sql.Tx, id int64, changed bool) error {
	// An older provider can return unchanged Markdown without attachments.
	if !changed {
		var staged bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM document_images WHERE document_id=? AND stage_page IS NOT NULL)", id).Scan(&staged); err != nil || !staged {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM document_images WHERE document_id=? AND stage_page IS NULL", id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE document_images SET stage_page=NULL WHERE document_id=? AND stage_page IS NOT NULL", id)
	return err
}

func imageManifest(ctx context.Context, q dbtx, id int64) ([]map[string]any, error) {
	// Pages may move while image IDs remain stable.
	rows, err := q.QueryContext(ctx, `SELECT id,src,
		json_extract(geometry,'$.bbox[2]') - json_extract(geometry,'$.bbox[0]'),
		json_extract(geometry,'$.bbox[3]') - json_extract(geometry,'$.bbox[1]'),
		json_extract(geometry,'$.page')
		FROM document_images WHERE document_id=? AND stage_page IS NULL
		ORDER BY json_extract(geometry,'$.page'),id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	images := []map[string]any{}
	for rows.Next() {
		var imageID int64
		var src string
		var width, height, page int
		if err := rows.Scan(&imageID, &src, &width, &height, &page); err != nil {
			return nil, err
		}
		images = append(images, map[string]any{"id": imageID, "src": src, "width": width, "height": height, "page": page})
	}
	return images, rows.Err()
}

func (a *app) getImage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	imageID, err := strconv.ParseInt(r.PathValue("imageId"), 10, 64)
	if err != nil {
		return missing()
	}
	select {
	case a.render <- struct{}{}:
		defer func() { <-a.render }()
	case <-r.Context().Done():
		return r.Context().Err()
	}
	var path, raw string
	var hash *string
	err = a.db.QueryRowContext(r.Context(), `SELECT d.path,i.geometry,i.sha256
		FROM document_images i JOIN documents d ON d.id=i.document_id
		WHERE i.document_id=? AND i.id=? AND i.stage_page IS NULL`, id, imageID).Scan(&path, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return missing()
	}
	if err != nil {
		return err
	}
	var geometry imageGeometry
	if json.Unmarshal([]byte(raw), &geometry) != nil {
		return missing()
	}
	var data []byte
	if hash != nil {
		data, err = loadImage(a.dir, *hash)
		if err != nil {
			log.Printf("Stored image %d unavailable, rendering from original: %v", imageID, err)
		}
	}
	if hash == nil || err != nil {
		data, err = a.imagePages.figure(path, geometry)
		if err != nil {
			return err
		}
	}
	w.Header().Set("Content-Type", "image/png")
	_, err = w.Write(data)
	return err
}
