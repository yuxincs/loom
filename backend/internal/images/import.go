package images

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/figure"
	"github.com/yuxincs/loom/backend/internal/files"
	"golang.org/x/sys/unix"
)

// A legacy MiniCPM recovery export is a sequence of independent, restartable
// document checkpoints. Attachments never change text or invalidate passages.
type imagePlan struct {
	ID     int64
	Path   string
	Digest string
	Pages  map[int][]imageEntry
}

type imageEntry struct {
	Index   *int   `json:"index"`
	ImageID *int64 `json:"image_id"`
	Src     string `json:"ref"`
}

type recoveredImage struct {
	imageEntry
	Geometry figure.Geometry
	SHA256   string
	Bytes    int64
}

// Paths in Markdown never reach the filesystem. Only integer export names
// and a verified relative original path are opened, without following links.
func openImageExport(dir *os.File, path string) (*os.File, error) {
	if path == "." || !fs.ValidPath(path) {
		return nil, errors.New("unsafe recovery path")
	}
	for {
		name, rest, more := strings.Cut(path, "/")
		f, err := files.OpenAt(int(dir.Fd()), name, more)
		if err != nil || !more {
			return f, err
		}
		defer f.Close()
		dir, path = f, rest
	}
}

func normalizedImageGeometry(data []byte) (figure.Geometry, error) {
	g, err := figure.ImportGeometry(data)
	if err != nil {
		return g, err
	}
	b := g.BBox
	if slices.Equal(g.Polygon, [][2]int{{b[0], b[1]}, {b[2], b[1]}, {b[2], b[3]}, {b[0], b[3]}}) {
		g.Polygon = nil
	}
	return g, nil
}

var imageExportName = regexp.MustCompile(`^imgs/input[A-Za-z0-9/_]*_img_in_[A-Za-z0-9/_]*_box_([0-9]+)_([0-9]+)_([0-9]+)_([0-9]+)\.png$`)

func recoveredImages(plan imagePlan, dir *os.File) ([]recoveredImage, error) {
	var entries []recoveredImage
	sizes := make(map[string]int64)
	for _, page := range slices.Sorted(maps.Keys(plan.Pages)) {
		for _, entry := range plan.Pages[page] {
			if entry.Index == nil || *entry.Index != len(entries) {
				return nil, errors.New("invalid image order")
			}
			f, err := openImageExport(dir, strconv.Itoa(len(entries))+".json")
			if err != nil {
				return nil, err
			}
			data, err := io.ReadAll(f)
			_ = f.Close()
			if err != nil {
				return nil, err
			}
			var d struct {
				SHA256 string
				Bytes  int64
			}
			if err := json.Unmarshal(data, &d); err != nil {
				return nil, err
			}
			g, err := normalizedImageGeometry(data)
			if err != nil {
				return nil, err
			}
			if g.Page != page || !figure.ValidHash(d.SHA256) || d.Bytes < 45 ||
				(sizes[d.SHA256] != 0 && sizes[d.SHA256] != d.Bytes) {
				return nil, errors.New("invalid PNG descriptor")
			}
			sizes[d.SHA256] = d.Bytes
			// SDK filenames round coordinates, the crop truncates them.
			bounds := imageExportName.FindStringSubmatch(entry.Src)
			if len(entry.Src) > 256 || bounds == nil {
				return nil, errors.New("invalid image reference")
			}
			for i, n := range g.BBox {
				x, err := strconv.ParseUint(bounds[i+1], 10, 32)
				if err != nil || int(x) < n-1 || int(x) > n+1 {
					return nil, errors.New("invalid image reference bounds")
				}
			}
			entries = append(entries, recoveredImage{entry, g, d.SHA256, d.Bytes})
		}
	}
	if len(entries) == 0 {
		return nil, errors.New("empty image plan")
	}
	return entries, nil
}

var legacyImageStart = regexp.MustCompile("imgs/input(/|_page_)")

type existingImage struct {
	id        int64
	needsHash bool
}

func verifyImagePlan(q db.Querier, original string, plan imagePlan, entries []recoveredImage) ([]existingImage, error) {
	var path, text string
	var pages *int
	err := q.QueryRow("SELECT d.path,d.content,r.pages FROM documents d JOIN ocr_refresh r ON r.document_id=d.id "+
		"WHERE d.id=? AND d.status='ready' AND r.state='applied'", plan.ID).Scan(&path, &text, &pages)
	if err != nil {
		return nil, err
	}
	same := path == original
	if !same {
		imported, err := db.HasTable(q, "imported_documents")
		if err != nil {
			return nil, err
		}
		if imported {
			err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM imported_documents i WHERE i.document_id=? AND i.source_path=? "+
				"AND NOT EXISTS (SELECT 1 FROM edited_documents WHERE document_id=i.document_id))", plan.ID, original).Scan(&same)
			if err != nil {
				return nil, err
			}
		}
	}
	for n := range plan.Pages {
		if n < 0 || pages != nil && n > *pages {
			same = false
		}
	}
	if !same || fmt.Sprintf("%x", sha256.Sum256([]byte(text))) != plan.Digest {
		return nil, errors.New("original or OCR no longer matches plan")
	}
	sources := legacyImageStart.FindAllStringIndex(text, -1)
	if len(sources) != len(entries) {
		return nil, errors.New("changed image source count")
	}
	rows, err := q.Query("SELECT id,stage_page,src,geometry,sha256 FROM document_images WHERE document_id=? ORDER BY id", plan.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var existing []existingImage
	for i, file := range entries {
		if !strings.HasPrefix(text[sources[i][0]:], file.Src) {
			return nil, errors.New("changed image source")
		}
		if !rows.Next() {
			if len(existing) != 0 || file.ImageID != nil {
				return nil, errors.New("missing planned image")
			}
			continue
		}
		var id int64
		var stage *int
		var src, raw string
		var hash *string
		if err := rows.Scan(&id, &stage, &src, &raw, &hash); err != nil {
			return nil, err
		}
		g, err := normalizedImageGeometry([]byte(raw))
		if err != nil || stage != nil || src != file.Src || !reflect.DeepEqual(g, file.Geometry) ||
			hash != nil && *hash != file.SHA256 || file.ImageID == nil && hash == nil || file.ImageID != nil && id != *file.ImageID {
			return nil, errors.New("changed or staged image")
		}
		existing = append(existing, existingImage{id, hash == nil})
	}
	if rows.Next() {
		return nil, errors.New("unexpected extra image")
	}
	return existing, rows.Err()
}

func readExportPNG(dir *os.File, d recoveredImage) ([]byte, error) {
	f, err := openImageExport(dir, strconv.Itoa(*d.Index)+".png")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != d.Bytes {
		return nil, errors.New("incorrect PNG size")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	b := d.Geometry.BBox
	if int64(len(data)) != d.Bytes || int(binary.BigEndian.Uint32(data[16:20])) != b[2]-b[0] || int(binary.BigEndian.Uint32(data[20:24])) != b[3]-b[1] {
		return nil, errors.New("PNG dimensions or size differ")
	}
	return data, nil
}

func (s *Store) importDocument(plan imagePlan, originals, crops *os.File) (int, error) {
	dir, err := imageDirectory(crops, strconv.FormatInt(plan.ID, 10), false)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	entries, err := recoveredImages(plan, dir)
	if err != nil {
		return 0, err
	}
	original := filepath.Join(originals.Name(), plan.Path)
	if _, err := verifyImagePlan(s.db, original, plan, entries); err != nil {
		return 0, err
	}
	f, err := openImageExport(originals, plan.Path)
	if err != nil {
		return 0, err
	}
	_ = f.Close()
	hashes := make([]string, len(entries))
	for i, d := range entries {
		hashes[i] = d.SHA256
	}
	batch, err := s.reserve(hashes)
	if err != nil {
		return 0, err
	}
	defer batch.Close()
	for _, d := range entries {
		png, err := readExportPNG(dir, d)
		if err != nil {
			return 0, err
		}
		if err := batch.put(s.db, d.SHA256, png); err != nil {
			return 0, err
		}
	}
	// Check ownership again inside the write transaction while all shard
	// locks are held. Triggers acknowledge even an identical retried update.
	added := 0
	err = db.Transaction(s.db, func(tx *sql.Tx) error {
		existing, err := verifyImagePlan(tx, original, plan, entries)
		if err != nil {
			return err
		}
		if len(existing) == 0 {
			crops := make([]figure.Crop, len(entries))
			for i, d := range entries {
				crops[i] = figure.Crop{Src: d.Src, SHA256: d.SHA256, Geometry: d.Geometry}
			}
			added = len(entries)
			return Insert(tx, plan.ID, nil, crops)
		}
		for i, d := range entries {
			row, err := tx.Exec("UPDATE document_images SET sha256=? WHERE id=? AND document_id=?", d.SHA256, existing[i].id, plan.ID)
			if err != nil {
				return err
			}
			if count, err := row.RowsAffected(); err != nil || count != 1 {
				return errors.New("missing recovered image")
			}
			if existing[i].needsHash {
				added++
			}
		}
		return nil
	})
	return added, err
}

// Import restores a legacy export one document at a time, verifying the original
// and transcript again before publishing each set of recovered figures.
// The counts describe completed checkpoints, including on partial failure.
func (s *Store) Import(plan, crops, originals string) (documents, images int, err error) {
	path, err := filepath.Abs(originals)
	if err != nil {
		return documents, images, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return documents, images, err
	}
	source, err := files.OpenAt(unix.AT_FDCWD, path, true)
	if err != nil {
		return documents, images, err
	}
	defer source.Close()
	dir, err := files.OpenAt(unix.AT_FDCWD, crops, true)
	if err != nil {
		return documents, images, err
	}
	defer dir.Close()
	f, err := files.OpenAt(unix.AT_FDCWD, plan, false)
	if err != nil {
		return documents, images, err
	}
	defer f.Close()
	docs := make(map[int64]bool)
	lines := bufio.NewReader(f)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return documents, images, err
		}
		if len(line) == 0 {
			break
		}
		var p imagePlan
		if err := json.Unmarshal(line, &p); err != nil {
			return documents, images, err
		}
		if p.ID <= 0 || docs[p.ID] {
			return documents, images, errors.New("invalid or duplicate document ID")
		}
		docs[p.ID] = true
		count, err := s.importDocument(p, source, dir)
		if err != nil {
			return documents, images, fmt.Errorf("image import for document %d: %w", p.ID, err)
		}
		documents++
		images += count
	}
	return documents, images, nil
}
