package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema/*.sql schema/*/*.sql
var schemas embed.FS

func schema(name string) string {
	b, err := schemas.ReadFile("schema/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type dbtx interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func openDB(dir string, write bool) (*sql.DB, error) {
	uri := url.URL{Scheme: "file", Path: filepath.Join(dir, "loom.sqlite")}
	q := url.Values{}
	timeout := 150
	if write {
		timeout = 10000
		q.Set("_txlock", "immediate")
	}
	// Apply these to every connection, including replacement connections.
	for _, pragma := range []string{fmt.Sprintf("busy_timeout(%d)", timeout), "foreign_keys(ON)", "synchronous(FULL)", "fullfsync(ON)"} {
		q.Add("_pragma", pragma)
	}
	uri.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(12)
	db.SetMaxIdleConns(4)
	// Reuse connections across a burst, then release idle WAL handles so
	// an offline operation can take the library's exclusive SQLite lock.
	db.SetConnMaxIdleTime(time.Second)
	return db, nil
}

func transaction(db *sql.DB, fn func(*sql.Tx) error) error {
	return transactionContext(context.Background(), db, fn)
}

func transactionContext(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func exists(q dbtx, stmt string, args ...any) (bool, error) {
	var yes bool
	err := q.QueryRow("SELECT EXISTS("+stmt+")", args...).Scan(&yes)
	return yes, err
}

func hasColumn(q dbtx, table, column string) (bool, error) {
	return exists(q, "SELECT 1 FROM pragma_table_info(?) WHERE name=?", table, column)
}

func hasTable(q dbtx, name string) (bool, error) {
	return exists(q, "SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", name)
}

func nullableJSON(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	if string(b) == "[]" || string(b) == "null" {
		return nil
	}
	return string(b)
}

func changed(r sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n != 0, err
}

func execAll(q dbtx, sqls ...string) error {
	for _, s := range sqls {
		if _, err := q.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

func column[T any](q dbtx, stmt string, args ...any) ([]T, error) {
	return columnContext[T](context.Background(), q, stmt, args...)
}

func columnContext[T any](ctx context.Context, q dbtx, stmt string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var v T
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (a *app) initialize() error {
	if err := a.migrate(); err != nil {
		return err
	}
	if err := execAll(a.db, schema("chunk_input.sql"), schema("latency_samples.sql")); err != nil {
		return err
	}
	if err := a.initRefresh(); err != nil {
		return err
	}
	if err := execAll(a.db, schema("ingest_jobs.sql"), schema("device_tokens.sql")); err != nil {
		return err
	}
	if err := a.initUploads(); err != nil {
		return err
	}
	if err := a.filesSchema(); err != nil {
		return err
	}
	if err := execAll(a.db, schema("collections.sql")); err != nil {
		return err
	}
	if dir := os.Getenv("LOOM_IMPORT"); dir != "" {
		if err := a.importLibrary(dir); err != nil {
			return err
		}
	}
	if err := a.initModels(); err != nil {
		return err
	}
	if err := a.initFiles(); err != nil {
		return err
	}
	return a.initDuplicates()
}

const dbVersion = 6

func (a *app) migrate() error {
	if err := execAll(a.db, "PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	return transaction(a.db, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > dbVersion {
			return fmt.Errorf("Unsupported Loom database version %d", version)
		}
		if version == dbVersion {
			return nil
		}
		if version < 5 {
			if err := a.migrateDocuments(tx, version); err != nil {
				return err
			}
		}
		return execAll(tx, schema("ranking/fts.sql"), fmt.Sprintf("PRAGMA user_version=%d", dbVersion))
	})
}

func (a *app) migrateDocuments(tx *sql.Tx, version int) error {
	if version > 0 {
		for _, col := range []string{"kind", "correspondent"} {
			found, err := hasColumn(tx, "documents", col)
			if err != nil {
				return err
			}
			if found {
				if err := execAll(tx, "ALTER TABLE documents DROP COLUMN "+col); err != nil {
					return err
				}
			}
		}
	}
	if version == 2 {
		return execAll(tx, "ALTER TABLE previous_chunks ADD COLUMN context TEXT NOT NULL DEFAULT ''")
	}
	if version >= 2 {
		return nil
	}
	existing, err := hasTable(tx, "documents")
	if err != nil {
		return err
	}
	if version == 0 {
		if existing {
			if err := execAll(tx, "ALTER TABLE documents RENAME TO legacy_documents"); err != nil {
				return err
			}
		}
		if err := execAll(tx, schema("schema.sql")); err != nil {
			return err
		}
	} else if err := execAll(tx, "ALTER TABLE document_chunks ADD COLUMN context TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := execAll(tx, schema("upgrade.sql")); err != nil {
		return err
	}
	if version == 0 && existing {
		err = execAll(tx, `INSERT INTO documents(id,title,date,pages,mime,path,content,tags,status)
            SELECT id,title,date,pages,mime,path,content,tags,status FROM legacy_documents;
            INSERT INTO previous_chunks(document_id,ordinal,text,model,vector)
            SELECT id,0,substr(title || char(10) || content,1,1500),model,vector FROM legacy_documents
            WHERE status='ready' AND vector IS NOT NULL AND model IS NOT NULL
                AND instr(title || content,char(0))=0;
            DROP TABLE legacy_documents;`)
	} else if version == 1 {
		err = execAll(tx, `INSERT INTO previous_chunks(document_id,ordinal,text,model,vector)
            SELECT document_id,ordinal,text,model,vector FROM document_chunks WHERE vector IS NOT NULL;
            DELETE FROM document_chunks;`)
	}
	if err != nil {
		return err
	}
	ids, err := column[int64](tx, "SELECT id FROM documents WHERE status='ready'")
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := writePassages(tx, id, nil); err != nil {
			return err
		}
	}
	return nil
}

// A one-time Paperless export import keeps the original path identity until
// the file worker has adopted its bytes into the managed library.
func (a *app) importLibrary(root string) error {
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
		known, err := exists(a.db, "SELECT 1 FROM imported_documents WHERE source_path=?", path)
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
	return transaction(a.db, func(tx *sql.Tx) error {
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
			title := d.Title
			if title == "" {
				title = d.Original
			}
			if title == "" {
				title = "Untitled"
			}
			date := d.Date
			if date == "" {
				date = d.Created
			}
			if date == "" {
				date = d.Added
			}
			date = firstChars(date, 10)
			var names []string
			for _, tag := range d.Tags {
				if n, ok := tags[tag]; ok {
					names = append(names, n)
				}
			}
			result, err := tx.Exec(`INSERT INTO documents(title,date,pages,mime,path,content,tags,status)
             SELECT ?,?,?,?,?,?,?,'ready'
             WHERE NOT EXISTS(SELECT 1 FROM edited_documents WHERE original_path=?5)
               AND NOT EXISTS(SELECT 1 FROM imported_documents WHERE source_path=?5)
             ON CONFLICT(path) DO NOTHING`, title, date, d.Pages, d.MIME, path, d.Content, strings.Join(names, " "))
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			id, err := result.LastInsertId()
			if err != nil {
				return err
			}
			if err = writePassages(tx, id, nil); err != nil {
				return err
			}
			if err = queueDocument(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}
