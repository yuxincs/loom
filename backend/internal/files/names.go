package files

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/rivo/uniseg"
	"github.com/yuxincs/loom/backend/internal/db"
	"golang.org/x/text/unicode/norm"
)

func fileNameKey(name string) string {
	return strings.ToLower(norm.NFC.String(name))
}

func fileTrim(c rune) bool { return c == '.' || unicode.IsSpace(c) }

func shortenFileStem(text string, budget int) string {
	if len(text) > budget {
		g := uniseg.NewGraphemes(text)
		for g.Next() {
			from, to := g.Positions()
			if to > budget {
				text = text[:from]
				break
			}
		}
	}
	return strings.TrimRightFunc(text, fileTrim)
}

// Titles remain untouched in SQLite. Sanitize only the derived filename.
func fileName(title, sourceMIME, output string) string {
	clean := strings.Map(func(c rune) rune {
		if c == '/' || c == '\\' || c == ':' || unicode.IsControl(c) {
			return '-'
		}
		return c
	}, title)
	stem := strings.TrimFunc(clean, fileTrim)
	ext := Suffix(output)
	sourceExt := Suffix(sourceMIME)
	for {
		i := strings.LastIndexByte(stem, '.')
		if i < 0 {
			break
		}
		tail := strings.ToLower(stem[i+1:])
		jpeg := ext == "jpg" && tail == "jpeg"
		heif := (sourceExt == "heic" || sourceExt == "heif") && (tail == "heic" || tail == "heif")
		if tail != ext && tail != sourceExt && !jpeg && !heif {
			break
		}
		stem = strings.TrimFunc(stem[:i], fileTrim)
	}
	stem = shortenFileStem(stem, 240)
	if stem == "" {
		stem = "Untitled"
	}
	return stem + "." + ext
}

func modifiedPath(dir, name string) (string, error) {
	if name == "" || name[0] == '.' || strings.ContainsAny(name, "/\\:") || strings.IndexFunc(name, unicode.IsControl) >= 0 || len(name) > 255 {
		return "", errors.New("invalid managed file name")
	}
	return filepath.Join(dir, "modified", name), nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (store *Store) filesSchema() error {
	return db.Transaction(store.write, func(tx *sql.Tx) error {
		pending, err := db.HasTable(tx, "pending_files")
		if err != nil {
			return err
		}
		managed, err := db.HasTable(tx, "modified_files")
		if err != nil {
			return err
		}
		migrate := pending && !managed
		if migrate {
			if err := db.ExecAll(tx, "DROP TRIGGER IF EXISTS files_change", "DROP TRIGGER IF EXISTS files_delete"); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(db.Schema("files/names.sql")); err != nil || !migrate {
			return err
		}
		// Preserve committed ID-based files. Claim any in-flight files too,
		// but force a rebuild since the old revision may be stale.
		rows, err := tx.Query(`SELECT id,path,mime,page_corrections FROM documents
			WHERE NOT EXISTS(SELECT 1 FROM pending_files WHERE document_id=id)`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var path, mime string
			var corrections *string
			if err := rows.Scan(&id, &path, &mime, &corrections); err != nil {
				return err
			}
			name := fmt.Sprintf("%d.%s", id, Suffix(outputMIME(mime, corrections)))
			if _, err := tx.Exec("INSERT INTO modified_files(document_id,name,name_key,base_key,revision) VALUES(?1,?2,?2,?2,?3)", id, name, Revision(path, corrections)); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		ids, err := db.Column[int64](tx, "SELECT document_id FROM pending_files")
		if err != nil {
			return err
		}
		for _, id := range ids {
			for _, ext := range []string{"pdf", "jpg", "png", "heic", "heif", "csv", "bin"} {
				name := fmt.Sprintf("%d.%s", id, ext)
				found, err := fileExists(filepath.Join(store.dir, "modified", name))
				if err != nil {
					return err
				}
				if found {
					if _, err := tx.Exec("INSERT INTO pending_file_names(document_id,name,name_key,base_key) VALUES(?1,?2,?2,?2)", id, name); err != nil {
						return err
					}
				}
			}
		}
		_, err = tx.Exec("INSERT INTO pending_files(document_id) SELECT document_id FROM modified_files")
		return err
	})
}

type fileTarget struct {
	name, key, base, path string
	replace               bool
}

// Both committed and pending names count. A pending operation can claim its
// own name after a crash, including a case change on a case-insensitive disk.
func (store *Store) reserveFileName(id int64, filename string) (*fileTarget, error) {
	i := strings.LastIndexByte(filename, '.')
	if i < 0 {
		return nil, errors.New("missing file extension")
	}
	stem, ext, base := filename[:i], filename[i:], fileNameKey(filename)
	for number := 1; ; number++ {
		name := filename
		if number > 1 {
			suffix := fmt.Sprintf(" (%d)", number)
			name = shortenFileStem(stem, 240-len(suffix)) + suffix + ext
		}
		path, err := modifiedPath(store.dir, name)
		if err != nil {
			return nil, err
		}
		target := &fileTarget{name: name, key: fileNameKey(name), base: base, path: path}
		free, err := store.fileNameFree(id, target)
		if err != nil {
			return nil, err
		}
		if !free {
			continue
		}
		_, err = store.write.Exec(`INSERT INTO pending_file_names(document_id,name,name_key,base_key)
			VALUES(?,?,?,?) ON CONFLICT(name) DO NOTHING`, id, name, target.key, base)
		return target, err
	}
}

func (store *Store) fileNameFree(id int64, target *fileTarget) (bool, error) {
	rows, err := store.write.Query(`SELECT document_id,name FROM modified_files WHERE name_key=?1
		UNION ALL SELECT document_id,name FROM pending_file_names WHERE name_key=?1`, target.key)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner int64
		var name string
		if err := rows.Scan(&owner, &name); err != nil {
			return false, err
		}
		if owner != id {
			return false, nil
		}
		if name == target.name {
			target.replace = true
		} else {
			old, err := modifiedPath(store.dir, name)
			if err != nil {
				return false, err
			}
			first, e1 := os.Lstat(old)
			second, e2 := os.Lstat(target.path)
			if e1 == nil && e2 == nil && os.SameFile(first, second) {
				target.replace = true
			}
		}
	}
	if err := rows.Err(); err != nil || target.replace {
		return target.replace, err
	}
	found, err := fileExists(target.path)
	return !found, err
}

func (store *Store) publishFile(tx *sql.Tx, id int64, temp string, output *fileTarget, rev string) (bool, error) {
	rows, err := tx.Query(`SELECT name,name_key,base_key FROM pending_file_names WHERE document_id=?1
		UNION SELECT name,name_key,base_key FROM modified_files WHERE document_id=?1`, id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var prior []fileTarget
	for rows.Next() {
		var old fileTarget
		if err := rows.Scan(&old.name, &old.key, &old.base); err != nil {
			return false, err
		}
		old.path, err = modifiedPath(store.dir, old.name)
		if err != nil {
			return false, err
		}
		prior = append(prior, old)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if output != nil {
		for _, old := range prior {
			if old.name != output.name && old.key == output.key {
				if err := removeManagedFile(old.path); err != nil {
					return false, err
				}
			}
		}
		if output.replace {
			err = os.Rename(temp, output.path)
		} else {
			// Don't overwrite an unrelated file that appeared after reservation.
			err = renameExclusive(temp, output.path)
			if errors.Is(err, os.ErrExist) {
				_, err = tx.Exec("DELETE FROM pending_file_names WHERE document_id=? AND name=?", id, output.name)
				return false, err
			}
		}
		if err != nil {
			return false, err
		}
		// Renaming a second hard link to the same inode can be a no-op.
		if err := removeManagedFile(temp); err != nil {
			return false, err
		}
		_, err = tx.Exec(`INSERT INTO modified_files(document_id,name,name_key,base_key,revision) VALUES(?,?,?,?,?)
			ON CONFLICT(document_id) DO UPDATE SET name=excluded.name,name_key=excluded.name_key,
			base_key=excluded.base_key,revision=excluded.revision`, id, output.name, output.key, output.base, rev)
		if err != nil {
			return false, err
		}
	}
	for _, old := range prior {
		if output != nil && old.key == output.key {
			continue
		}
		if err := removeManagedFile(old.path); err != nil {
			return false, err
		}
		// A released name can promote a different document to its unsuffixed
		// title. The queue processes these in ascending ID order.
		_, err = tx.Exec(`INSERT INTO pending_files(document_id)
			SELECT document_id FROM modified_files
			WHERE document_id<>?1 AND (base_key=?2 OR base_key=?3) AND name_key<>base_key
			ON CONFLICT(document_id) DO NOTHING`, id, old.base, old.key)
		if err != nil {
			return false, err
		}
	}
	return true, nil
}
