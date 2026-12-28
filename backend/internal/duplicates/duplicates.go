// Package duplicates maintains file and text fingerprints and finds matching documents.
package duplicates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"io"
	"log"
	"os"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/textutil"
)

func Init(write, reads *sql.DB) error {
	if err := db.ExecAll(write, db.Schema("duplicates.sql")); err != nil {
		return err
	}
	var after int64
	for {
		rows, err := reads.Query(`SELECT id,path FROM documents LEFT JOIN document_fingerprints ON document_id=id
            WHERE id>? AND file_sha256 IS NULL ORDER BY id LIMIT 64`, after)
		if err != nil {
			return err
		}
		batch := map[int64][]byte{}
		for rows.Next() {
			var path string
			if err = rows.Scan(&after, &path); err != nil {
				_ = rows.Close()
				return err
			}
			hash, e := Fingerprint(path)
			if e != nil {
				log.Printf("Could not fingerprint document %d", after)
			}
			batch[after] = hash
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if err = rows.Err(); err != nil || len(batch) == 0 {
			return err
		}
		err = db.Transaction(write, func(tx *sql.Tx) error {
			for id, hash := range batch {
				if err := SetFileHash(tx, id, hash); err != nil {
					return err
				}
				if err := PublishText(tx, id); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
}

func Fingerprint(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return nil, err
	}
	return hash.Sum(nil), nil
}

func SetFileHash(q db.Querier, id int64, hash []byte) error {
	_, err := q.Exec(`INSERT INTO document_fingerprints(document_id,file_sha256) VALUES(?,?)
        ON CONFLICT(document_id) DO UPDATE SET file_sha256=excluded.file_sha256,text_sha256=NULL`, id, hash)
	return err
}

func Find(q db.Querier, hash []byte) (int64, error) {
	rows, err := q.Query(`SELECT id,path FROM document_fingerprints JOIN documents ON id=document_id
        WHERE file_sha256=? ORDER BY CASE status WHEN 'ready' THEN 0 WHEN 'processing' THEN 1 ELSE 2 END,id`, hash)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var path string
		if err = rows.Scan(&id, &path); err != nil {
			return 0, err
		}
		if current, err := Fingerprint(path); err == nil && bytes.Equal(hash, current) {
			return id, nil
		}
	}
	return 0, rows.Err()
}

// Hash readable content only. Markdown delimiters, link destinations, image
// references and whitespace differences should not split matching scans.
func textFingerprint(pages int, markdown string) []byte {
	if pages <= 0 {
		return nil
	}
	var visible strings.Builder
	source := []byte(markdown)
	parser := goldmark.New(goldmark.WithExtensions(extension.Table)).Parser()
	doc := parser.Parse(text.NewReader(source))
	_ = ast.Walk(doc, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			switch n.(type) {
			case *ast.Paragraph, *ast.Heading, *ast.ListItem, *extast.TableCell, *ast.CodeBlock, *ast.FencedCodeBlock:
				visible.WriteByte(' ')
			}
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Image:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			s := node.Value(source)
			if !node.IsRaw() && node.Parent().Kind() != ast.KindCodeSpan {
				s = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(s)))
			}
			visible.Write(s)
			if node.HardLineBreak() || node.SoftLineBreak() {
				visible.WriteByte(' ')
			}
		case *ast.String:
			visible.Write(node.Value)
		case *ast.AutoLink:
			visible.Write(node.Label(source))
		case *ast.ThematicBreak:
			visible.WriteByte(' ')
		case *ast.CodeBlock, *ast.FencedCodeBlock:
			visible.Write(n.Lines().Value(source))
		case *ast.HTMLBlock:
			raw := string(n.Lines().Value(source))
			for part := range strings.SplitSeq(raw, "<") {
				if _, s, ok := strings.Cut(part, ">"); ok {
					visible.WriteByte(' ')
					visible.WriteString(s)
				} else if !strings.HasPrefix(raw, "<") {
					visible.WriteString(part)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	count := 0
	for _, r := range visible.String() {
		if textutil.IsAlphanumeric(r) {
			count++
		}
		if count == 64 {
			break
		}
	}
	if count < 64 {
		return nil
	}
	hash := sha256.New()
	hash.Write(binary.BigEndian.AppendUint32(nil, uint32(pages)))
	lower := cases.Lower(language.Und)
	for word := range strings.FieldsSeq(visible.String()) {
		hash.Write([]byte(lower.String(word)))
		hash.Write([]byte{' '})
	}
	return hash.Sum(nil)
}

func PublishText(q db.Querier, id int64) error {
	var pages int
	var body string
	var ready bool
	err := q.QueryRow("SELECT coalesce(pages,0),content,status='ready' FROM documents WHERE id=?", id).Scan(&pages, &body, &ready)
	if err != nil {
		return err
	}
	var hash []byte
	if ready {
		hash = textFingerprint(pages, body)
	}
	_, err = q.Exec("UPDATE document_fingerprints SET text_sha256=? WHERE document_id=?", hash, id)
	return err
}

func Matches(ctx context.Context, q db.Querier, id int64) ([]map[string]any, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,title,date,kind FROM document_matches JOIN documents ON id=other_id
        WHERE document_id=? ORDER BY kind,id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var other int64
		var title, date, kind string
		if err = rows.Scan(&other, &title, &date, &kind); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": other, "title": title, "date": date, "kind": kind})
	}
	return out, rows.Err()
}
