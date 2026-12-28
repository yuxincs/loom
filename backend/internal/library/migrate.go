package library

import (
	"database/sql"
	"fmt"
	"os"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/index"
)

func (l *Library) initialize() error {
	if err := l.migrate(); err != nil {
		return err
	}
	if err := db.ExecAll(l.db, db.Schema("chunk_input.sql"), db.Schema("latency_samples.sql")); err != nil {
		return err
	}
	if err := l.Refresh.Init(); err != nil {
		return err
	}
	if err := db.ExecAll(l.db, db.Schema("ingest_jobs.sql"), db.Schema("device_tokens.sql")); err != nil {
		return err
	}
	if err := l.Files.InitSchema(); err != nil {
		return err
	}
	if err := db.ExecAll(l.db, db.Schema("collections.sql")); err != nil {
		return err
	}
	if err := l.Workflows.Init(os.Getenv("LOOM_WEBHOOKS")); err != nil {
		return err
	}
	if dir := os.Getenv("LOOM_IMPORT"); dir != "" {
		if err := l.importLibrary(dir); err != nil {
			return err
		}
	}
	if err := l.Models.Init(l.db); err != nil {
		return err
	}
	if err := l.Files.Adopt(); err != nil {
		return err
	}
	return duplicates.Init(l.db, l.reads)
}

const dbVersion = 6

func (l *Library) migrate() error {
	if err := db.ExecAll(l.db, "PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	return db.Transaction(l.db, func(tx *sql.Tx) error {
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
			if err := migrateDocuments(tx, version); err != nil {
				return err
			}
		}
		return db.ExecAll(tx, db.Schema("ranking/fts.sql"), fmt.Sprintf("PRAGMA user_version=%d", dbVersion))
	})
}

func migrateDocuments(tx *sql.Tx, version int) error {
	if version > 0 {
		for _, col := range []string{"kind", "correspondent"} {
			found, err := db.HasColumn(tx, "documents", col)
			if err != nil {
				return err
			}
			if found {
				if err := db.ExecAll(tx, "ALTER TABLE documents DROP COLUMN "+col); err != nil {
					return err
				}
			}
		}
	}
	if version == 2 {
		return db.ExecAll(tx, "ALTER TABLE previous_chunks ADD COLUMN context TEXT NOT NULL DEFAULT ''")
	}
	if version >= 2 {
		return nil
	}
	existing, err := db.HasTable(tx, "documents")
	if err != nil {
		return err
	}
	if version == 0 {
		if existing {
			if err := db.ExecAll(tx, "ALTER TABLE documents RENAME TO legacy_documents"); err != nil {
				return err
			}
		}
		if err := db.ExecAll(tx, db.Schema("schema.sql")); err != nil {
			return err
		}
	} else if err := db.ExecAll(tx, "ALTER TABLE document_chunks ADD COLUMN context TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ExecAll(tx, db.Schema("upgrade.sql")); err != nil {
		return err
	}
	if version == 0 && existing {
		err = db.ExecAll(tx, `INSERT INTO documents(id,title,date,pages,mime,path,content,tags,status)
            SELECT id,title,date,pages,mime,path,content,tags,status FROM legacy_documents;
            INSERT INTO previous_chunks(document_id,ordinal,text,model,vector)
            SELECT id,0,substr(title || char(10) || content,1,1500),model,vector FROM legacy_documents
            WHERE status='ready' AND vector IS NOT NULL AND model IS NOT NULL
                AND instr(title || content,char(0))=0;
            DROP TABLE legacy_documents;`)
	} else if version == 1 {
		err = db.ExecAll(tx, `INSERT INTO previous_chunks(document_id,ordinal,text,model,vector)
            SELECT document_id,ordinal,text,model,vector FROM document_chunks WHERE vector IS NOT NULL;
            DELETE FROM document_chunks;`)
	}
	if err != nil {
		return err
	}
	ids, err := db.Column[int64](tx, "SELECT id FROM documents WHERE status='ready'")
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := index.WritePassages(tx, id, nil); err != nil {
			return err
		}
	}
	return nil
}
