package regressions

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// These pre-collection layouts differ in where a single reusable vector
// lives. Start with the bytes and actual model output from a public upload.
func migrations(lib *runner.Library) {
	source := lib.Backend.DB()
	defer source.Close()
	id := lib.IDs["january"]
	var title, date, content, model string
	var vector []byte
	check.OK(source.QueryRow(`SELECT d.title,d.date,d.content,c.model,c.vector
        FROM documents d JOIN document_chunks c ON c.document_id=d.id
        WHERE d.id=? AND c.ordinal=0 AND c.context||c.text=d.title||char(10)||d.content`, id).
		Scan(&title, &date, &content, &model, &vector))
	original := lib.Doc("january").Bytes
	for version := 0; version <= 2; version++ {
		name := fmt.Sprintf("schema-v%d", version)
		check.Run(name, func() {
			root := filepath.Join(lib.Root, name)
			check.OK(os.Mkdir(root, 0700))
			path := filepath.Join(root, "original.png")
			check.OK(os.WriteFile(path, original, 0400))
			uri := url.URL{Scheme: "file", Path: filepath.Join(root, "loom.sqlite")}
			db := check.Must(sql.Open("sqlite", uri.String()))
			defer db.Close()
			check.Must(db.Exec(`CREATE TABLE documents (
                id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL,
                date TEXT NOT NULL, pages INTEGER, mime TEXT NOT NULL, path TEXT NOT NULL UNIQUE,
                content TEXT NOT NULL, tags TEXT NOT NULL, status TEXT NOT NULL,
                kind TEXT, correspondent TEXT)`))
			check.Must(db.Exec(`INSERT INTO documents(id,title,date,pages,mime,path,content,tags,status)
                VALUES (?,?,?,1,'image/png',?,?,'','ready')`, id, title, date, path, content))
			if version == 0 {
				check.Must(db.Exec(`ALTER TABLE documents ADD COLUMN model TEXT;
                    ALTER TABLE documents ADD COLUMN vector BLOB`))
				check.Must(db.Exec("UPDATE documents SET model=?,vector=?", model, vector))
			} else {
				check.Must(db.Exec(`CREATE TABLE document_chunks (
                    document_id INTEGER REFERENCES documents(id) ON DELETE CASCADE,
                    ordinal INTEGER, start_char INTEGER, end_char INTEGER, text TEXT,
                    model TEXT, vector BLOB, PRIMARY KEY(document_id,ordinal))`))
				input := title + "\n" + content
				check.Must(db.Exec(`INSERT INTO document_chunks VALUES (?,0,0,?,?,?,?)`, id, utf8.RuneCountInString(input), input, model, vector))
				if version == 2 {
					// The application exited halfway through a passage rebuild.
					check.Must(db.Exec(`ALTER TABLE document_chunks ADD COLUMN context TEXT NOT NULL DEFAULT '';
                        CREATE TABLE previous_chunks (
                            document_id INTEGER REFERENCES documents(id) ON DELETE CASCADE,
                            ordinal INTEGER, text TEXT, model TEXT, vector BLOB,
                            PRIMARY KEY(document_id,ordinal));
                        INSERT INTO previous_chunks SELECT document_id,ordinal,text,model,vector FROM document_chunks;
                        UPDATE document_chunks SET model=NULL, vector=NULL;
                        CREATE VIEW searchable_chunks AS
                            SELECT document_id,ordinal,text,model,vector FROM previous_chunks UNION ALL
                            SELECT document_id,ordinal,text,model,vector FROM document_chunks c
                            WHERE vector IS NOT NULL AND NOT EXISTS (
                                SELECT 1 FROM previous_chunks p WHERE p.document_id=c.document_id AND p.model=c.model)`))
				}
			}
			check.Must(db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)))
			check.OK(db.Close())

			before := len(lib.Runtime.Embeddings.Calls())
			app := runner.Start(root, lib.Runtime.URL)
			defer app.Stop()
			app.Wait(1, 15)
			check.Expect(len(lib.Runtime.Embeddings.Calls()), before, "unexpected re-embedding")
			endpoint := fmt.Sprintf("/documents/%d", id)
			doc := app.JSON(endpoint)
			check.Expect(doc["title"], title, "preserved title")
			check.Expect(doc["content"], content, "preserved OCR")
			check.Expect(doc["date"], date, "preserved date")
			check.That(bytes.Equal(app.Do(app.Get(endpoint+"/file?variant=original"), 200).Body, original), "changed original")
			top(app.Search(Object{"q": "Orchard"}), 1, id)
			upgraded := app.DB()
			defer upgraded.Close()
			check.Expect(runner.Scalar[int](upgraded, "PRAGMA user_version"), 6, "upgraded schema")
			check.Expect(recoveryCount(upgraded, "previous_chunks"), 0, "superseded chunks")
			check.That(bytes.Equal(runner.Scalar[[]byte](upgraded, "SELECT vector FROM document_chunks WHERE model=?", model), vector), "changed vector")
			app.Audit()
		})
	}
}
