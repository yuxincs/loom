package document

import (
	"database/sql"
	"errors"

	"github.com/yuxincs/loom/backend/internal/collections"
	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/index"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/problem"
)

func (s *Service) publishComposition(tx *sql.Tx, sources []composeSource, c *composition, newPDF *replacement) (int64, string, error) {
	var id int64
	var retired string
	var err error
	reindex := true
	if c.order != nil {
		old := sources[0]
		id = old.id
		retired, err = s.publishEdit(tx, old, c.order, newPDF)
		reindex = old.title != newPDF.title || old.text != newPDF.text
	} else {
		id, err = publishMerge(tx, sources, c.receipt, newPDF)
	}
	if err != nil {
		return 0, "", err
	}
	if err := duplicates.SetFileHash(tx, id, newPDF.hash); err != nil {
		return 0, "", err
	}
	if err := duplicates.PublishText(tx, id); err != nil {
		return 0, "", err
	}
	if reindex {
		_, model, _ := s.deps.Models.IndexingState()
		if err := index.WritePassages(tx, id, model); err != nil {
			return 0, "", err
		}
		if _, err := tx.Exec("DELETE FROM previous_chunks WHERE document_id=?", id); err != nil {
			return 0, "", err
		}
		if err := collections.QueueDocument(tx, id); err != nil {
			return 0, "", err
		}
	}
	if err := metrics.Record(tx, "metadata", newPDF.metadataMS); err != nil {
		return 0, "", err
	}
	// Copy image references and reuse existing embeddings before removing
	// any selected inputs. All changes become visible in this one commit.
	if c.deleteSources {
		for _, src := range sources {
			ok, err := db.Changed(tx.Exec("DELETE FROM documents WHERE id=?", src.id))
			if err != nil {
				return 0, "", err
			}
			if !ok {
				return 0, "", problem.ErrStale
			}
		}
	}
	ok, err := db.Changed(tx.Exec("DELETE FROM pending_uploads WHERE name=?", newPDF.name))
	if err != nil {
		return 0, "", err
	}
	if !ok {
		return 0, "", errors.New("missing PDF reservation")
	}
	return id, retired, nil
}

func (s *Service) publishEdit(tx *sql.Tx, old composeSource, order []int, p *replacement) (string, error) {
	// Pin the very first original. Later working copies become durable
	// pending deletions in the transaction that swaps the live path.
	first, err := db.Changed(tx.Exec(`INSERT INTO edited_documents(document_id,original_path) VALUES(?,?)
		ON CONFLICT(document_id) DO NOTHING`, old.id, old.path))
	if err != nil {
		return "", err
	}
	var retired string
	if !first {
		retired = s.deps.Files.ManagedName(old.path)
		if retired == "" {
			return "", errors.New("invalid working copy")
		}
		if _, err := tx.Exec("INSERT INTO pending_uploads(name) VALUES(?)", retired); err != nil {
			return "", err
		}
	}
	_, err = tx.Exec("UPDATE documents SET path=?,title=?,content=?,page_ranges=?,page_corrections=?,pages=? WHERE id=?",
		p.path, p.title, p.text, db.NullableJSON(p.ranges), db.NullableJSON(p.corrections), p.pages, old.id)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM ocr_refresh WHERE document_id=?", old.id); err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM document_images WHERE document_id=? AND stage_page IS NOT NULL", old.id); err != nil {
		return "", err
	}
	return retired, moveImages(tx, old.id, order)
}

func publishMerge(tx *sql.Tx, sources []composeSource, key *receipt, p *replacement) (int64, error) {
	result, err := tx.Exec(`INSERT INTO documents(path,title,content,page_ranges,page_corrections,pages,mime,status)
		VALUES(?,?,?,?,?,?,'application/pdf','ready')`, p.path, p.title, p.text, db.NullableJSON(p.ranges), db.NullableJSON(p.corrections), p.pages)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	offset := 0
	for _, s := range sources {
		_, err = tx.Exec(`INSERT INTO document_images(document_id,src,geometry,sha256)
			SELECT ?1,src,json_set(geometry,'$.page',json_extract(geometry,'$.page')+?2),sha256
			FROM document_images WHERE document_id=?3 AND stage_page IS NULL
			ORDER BY json_extract(geometry,'$.page'),id`, id, offset, s.id)
		if err != nil {
			return 0, err
		}
		offset += s.pages
	}
	return id, key.record(tx, id, false)
}

func moveImages(tx *sql.Tx, id int64, order []int) error {
	// Compute moves from a single snapshot, so swaps cannot move a figure twice.
	dest := make(map[int]int, len(order))
	for i, page := range order {
		dest[page] = i + 1
	}
	rows, err := tx.Query(`SELECT id,json_extract(geometry,'$.page') FROM document_images
		WHERE document_id=? AND stage_page IS NULL`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	type move struct {
		id int64
		to int
	}
	var moves []move
	for rows.Next() {
		var imageID int64
		var page int
		if err := rows.Scan(&imageID, &page); err != nil {
			return err
		}
		if to := dest[page]; to != page {
			moves = append(moves, move{imageID, to})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range moves {
		if m.to == 0 {
			_, err = tx.Exec("DELETE FROM document_images WHERE id=?", m.id)
		} else {
			_, err = tx.Exec("UPDATE document_images SET geometry=json_set(geometry,'$.page',?) WHERE id=?", m.to, m.id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
