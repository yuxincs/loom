package index

import (
	"database/sql"
	"errors"

	"github.com/yuxincs/loom/backend/internal/chunk"
	"github.com/yuxincs/loom/backend/internal/vector"
)

// Capture both generations before replacing any ordinal. An edit may move
// passages or supersede an incomplete rebuild. A vector belongs to its
// exact model and full input, including Markdown context.
func previousVectors(tx *sql.Tx, id int64, model *vector.Model) (map[string]vector.Value, error) {
	rows, err := tx.Query(`SELECT context||text,model,vector FROM previous_chunks WHERE document_id=?1
        UNION ALL SELECT context||text,model,vector FROM document_chunks
        WHERE document_id=?1 AND vector IS NOT NULL`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	previous := map[string]vector.Value{}
	for rows.Next() {
		var text string
		var v vector.Value
		if err = rows.Scan(&text, &v.ID, &v.Data); err != nil {
			return nil, err
		}
		if model == nil || model.Matches(v) {
			previous[text] = v
		}
	}
	return previous, rows.Err()
}

// WritePassages replaces the document's index in the caller's transaction.
// With no known model, only existing vectors for this document may be reused.
func WritePassages(tx *sql.Tx, id int64, model *vector.Model) error {
	var title, body string
	err := tx.QueryRow("SELECT title,content FROM documents WHERE id=?", id).Scan(&title, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	previous, err := previousVectors(tx, id, model)
	if err != nil {
		return err
	}
	insert, err := tx.Prepare(`INSERT INTO document_chunks(document_id,ordinal,start_char,end_char,text,context,model,vector)
        VALUES(?,?,?,?,?,?,?,?)
        ON CONFLICT(document_id,ordinal) DO UPDATE SET
          start_char=excluded.start_char,end_char=excluded.end_char,
          text=excluded.text,context=excluded.context,model=excluded.model,vector=excluded.vector
        WHERE (start_char,end_char,text,context,model,vector) IS NOT
              (excluded.start_char,excluded.end_char,excluded.text,excluded.context,excluded.model,excluded.vector)`)
	if err != nil {
		return err
	}
	defer insert.Close()
	ordinal := 0
	for passage, err := range chunk.Split(title, body) {
		if err != nil {
			return err
		}
		input := passage.Context + passage.Text
		v, ok := previous[input]
		if !ok && model != nil {
			v, err = cached(tx, model, input)
			if err != nil {
				return err
			}
		}
		var source any
		if v.Data != nil {
			source = v.ID
		}
		if _, err = insert.Exec(id, ordinal, passage.Start, passage.End, passage.Text, passage.Context, source, v.Data); err != nil {
			return err
		}
		ordinal++
	}
	if _, err = tx.Exec("DELETE FROM document_chunks WHERE document_id=? AND ordinal>=?", id, ordinal); err != nil {
		return err
	}
	return finishChunks(tx, id)
}

func finishChunks(tx *sql.Tx, id int64) error {
	_, err := tx.Exec(`DELETE FROM previous_chunks WHERE document_id=?1 AND NOT EXISTS
        (SELECT 1 FROM document_chunks WHERE document_id=?1 AND vector IS NULL)`, id)
	return err
}
