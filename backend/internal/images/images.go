// Package images manages the document image manifest, content-addressed PNG
// storage and on-demand rendering of figures from the original document.
package images

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/figure"
	"github.com/yuxincs/loom/backend/internal/problem"
	"github.com/yuxincs/loom/backend/internal/worker"
)

// Store coordinates figure storage, rendering and recovery for one library.
type Store struct {
	dir     string
	db      *sql.DB
	pages   imagePages
	cleanup worker.Signal
}

// New uses the caller's write pool for this library. The caller owns the pool.
func New(dir string, write *sql.DB) *Store {
	return &Store{dir: dir, db: write, cleanup: worker.NewSignal()}
}

// Insert writes references into the caller's document transaction. A non-nil
// stagePage offsets and stages the crops until Publish replaces the manifest.
func Insert(tx *sql.Tx, id int64, stagePage *int, crops []figure.Crop) error {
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
		if !crop.Geometry.Valid() {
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

// Publish promotes the staged images in the same transaction as the OCR text.
func Publish(tx *sql.Tx, id int64, changed bool) error {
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

// Manifest returns the public descriptors in page order without opening any PNGs.
func Manifest(ctx context.Context, q db.Querier, id int64) ([]map[string]any, error) {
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

// Get loads a verified PNG or renders its crop from the document if necessary.
func (s *Store) Get(ctx context.Context, id, imageID int64) ([]byte, error) {
	var path, raw string
	var hash *string
	err := s.db.QueryRowContext(ctx, `SELECT d.path,i.geometry,i.sha256
		FROM document_images i JOIN documents d ON d.id=i.document_id
		WHERE i.document_id=? AND i.id=? AND i.stage_page IS NULL`, id, imageID).Scan(&path, &raw, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, problem.ErrMissing
	}
	if err != nil {
		return nil, err
	}
	var geometry figure.Geometry
	if json.Unmarshal([]byte(raw), &geometry) != nil {
		return nil, problem.ErrMissing
	}
	if hash != nil {
		data, err := loadImage(s.dir, *hash)
		if err == nil {
			return data, nil
		}
		log.Printf("Stored image %d unavailable, rendering from original: %v", imageID, err)
	}
	return s.pages.figure(path, geometry)
}
