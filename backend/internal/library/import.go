package library

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/index"
	"github.com/yuxincs/loom/backend/internal/textutil"
)

// A one-time Paperless export import keeps the original path identity until
// the file worker has adopted its bytes into the managed library.
func (l *Library) importLibrary(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	read := func(file string, into any) error {
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return err
		}
		return json.Unmarshal(data, into)
	}
	var meta struct {
		Tags []struct {
			ID   int64
			Name string
		}
	}
	var sources []struct {
		ID, Bytes *int64
		Path      string
	}
	var documents []struct {
		ID                             *int64
		Title, Created, Added, Content string
		Date                           string `json:"created_date"`
		Original                       string `json:"original_file_name"`
		MIME                           string `json:"mime_type"`
		Pages                          *int   `json:"page_count"`
		Deleted                        any    `json:"deleted_at"`
		Tags                           []int64
	}
	if err = read("metadata.json", &meta); err != nil {
		return err
	}
	if err = read("raw_documents/index.json", &sources); err != nil {
		return err
	}
	if err = read("documents.json", &documents); err != nil {
		return err
	}
	if sources == nil || documents == nil {
		return fmt.Errorf("expected a file index and document list")
	}
	tags := map[int64]string{}
	for _, t := range meta.Tags {
		tags[t.ID] = t.Name
	}
	files := map[int64]string{}
	for _, f := range sources {
		if f.ID == nil || f.Path == "" {
			return fmt.Errorf("missing import file ID or path")
		}
		path := filepath.Clean(f.Path)
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		known, err := db.Exists(l.db, "SELECT 1 FROM imported_documents WHERE source_path=?", path)
		if err != nil {
			return err
		}
		if !known {
			path, err = filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			if !strings.HasPrefix(path, filepath.Join(root, "raw_documents")+string(os.PathSeparator)) || !info.Mode().IsRegular() || f.Bytes == nil || info.Size() != *f.Bytes {
				return fmt.Errorf("invalid source for imported document %d", *f.ID)
			}
		}
		files[*f.ID] = path
	}
	return db.Transaction(l.db, func(tx *sql.Tx) error {
		for _, d := range documents {
			if d.Deleted != nil {
				continue
			}
			if d.ID == nil {
				return fmt.Errorf("missing imported document ID")
			}
			path, ok := files[*d.ID]
			if !ok || d.MIME == "" {
				return fmt.Errorf("missing original for document %d", *d.ID)
			}
			title := cmp.Or(d.Title, d.Original, "Untitled")
			date := textutil.First(cmp.Or(d.Date, d.Created, d.Added), 10)
			var names []string
			for _, tag := range d.Tags {
				if n, ok := tags[tag]; ok {
					names = append(names, n)
				}
			}
			var id int64
			err := tx.QueryRow(`INSERT INTO documents(title,date,pages,mime,path,content,tags,status)
             SELECT ?,?,?,?,?,?,?,'ready'
             WHERE NOT EXISTS(SELECT 1 FROM edited_documents WHERE original_path=?5)
               AND NOT EXISTS(SELECT 1 FROM imported_documents WHERE source_path=?5)
             ON CONFLICT(path) DO NOTHING RETURNING id`,
				title, date, d.Pages, d.MIME, path, d.Content, strings.Join(names, " ")).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err = index.WritePassages(tx, id, nil); err != nil {
				return err
			}
			if err = collections.QueueDocument(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}
