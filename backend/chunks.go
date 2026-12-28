package main

import (
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"
)

func (a *app) replacePassages(tx *sql.Tx, id int64) error {
	_, model, _ := a.models.indexingState()
	return writePassages(tx, id, model)
}

type storedVector struct {
	id   string
	data []byte
}

// Capture both generations before replacing any ordinal. An edit may move
// passages or supersede an incomplete rebuild. A vector belongs to its
// exact model and full input, including Markdown context.
func previousVectors(tx *sql.Tx, id int64, model *vectorModel) (map[string]storedVector, error) {
	rows, err := tx.Query(`SELECT context||text,model,vector FROM previous_chunks WHERE document_id=?1
        UNION ALL SELECT context||text,model,vector FROM document_chunks
        WHERE document_id=?1 AND vector IS NOT NULL`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	previous := map[string]storedVector{}
	for rows.Next() {
		var text string
		var v storedVector
		if err = rows.Scan(&text, &v.id, &v.data); err != nil {
			return nil, err
		}
		if model == nil || model.matches(v) {
			previous[text] = v
		}
	}
	return previous, rows.Err()
}

func writePassages(tx *sql.Tx, id int64, model *vectorModel) error {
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
	chars := []rune(title + "\n" + body)
	ordinal := 0
	for _, span := range passages(title, body, chars) {
		text := string(chars[span.start:span.end])
		if strings.TrimSpace(text) == "" {
			continue
		}
		if span.end-span.start+utf8.RuneCountInString(span.context) > chunkLimit {
			return errors.New("Passage exceeds embedding limit")
		}
		input := span.context + text
		v, ok := previous[input]
		if !ok && model != nil {
			v, err = model.cached(tx, input)
			if err != nil {
				return err
			}
		}
		var source any
		if v.data != nil {
			source = v.id
		}
		if _, err = insert.Exec(id, ordinal, span.start, span.end, text, span.context, source, v.data); err != nil {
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

func (j *embeddingJob) store(tx *sql.Tx, v storedVector) error {
	// Accept a moved passage only when its complete input still matches.
	const update = `UPDATE document_chunks SET model=?,vector=?
        WHERE document_id=? AND context||text=?
          AND (vector IS NULL OR (ordinal,document_id) IN embedding_replacements)`
	ok, err := changed(tx.Exec(update+" AND ordinal=?", v.id, v.data, j.id, j.input, j.ordinal))
	if err == nil && !ok {
		ok, err = changed(tx.Exec(update, v.id, v.data, j.id, j.input))
	}
	if err != nil || !ok {
		return err
	}
	return finishChunks(tx, j.id)
}
