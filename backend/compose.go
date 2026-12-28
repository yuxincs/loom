package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// The same file can have different corrections. Include them in the version
// used by downloads, previews, client caches, edits and merges.
func revision(path string, corrections *string) string {
	h := sha256.New()
	h.Write([]byte(path))
	if corrections != nil {
		h.Write([]byte{0})
		h.Write([]byte(*corrections))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func stale() error {
	return fail(http.StatusConflict, "A document has changed. Reopen it and try again.")
}

type sourceRef struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

func (s *sourceRef) UnmarshalJSON(raw []byte) error {
	var fields jsonFields
	if err := json.Unmarshal(raw, &fields); err != nil || !fields.read("id", &s.ID) || !fields.read("revision", &s.Revision) {
		return errors.New("Expected a document ID and revision")
	}
	return nil
}

type composition struct {
	refs          []sourceRef
	order         []int // nil for a merge
	receipt       *receipt
	deleteSources bool
}

func (a *app) edit(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var fields jsonFields
	var revision string
	var pages []int
	if err := decodeJSON(r, &fields, false); err != nil || !fields.read("revision", &revision) || !fields.read("pages", &pages) {
		return bad("Expected a revision and page numbers")
	}
	seen := make(map[int]bool)
	for _, p := range pages {
		if p <= 0 || p > math.MaxUint32 || seen[p] {
			return bad("Keep at least one page and select each page only once")
		}
		seen[p] = true
	}
	if len(seen) == 0 {
		return bad("Keep at least one page and select each page only once")
	}
	c := composition{refs: []sourceRef{{id, revision}}, order: pages}
	return a.compose(w, &c)
}

func (a *app) merge(w http.ResponseWriter, r *http.Request) error {
	var fields jsonFields
	var sources []sourceRef
	var deleteSources bool
	if err := decodeJSON(r, &fields, false); err != nil || !fields.read("sources", &sources) ||
		(fields["delete_sources"] != nil && !fields.read("delete_sources", &deleteSources)) {
		return bad("Expected documents and their revisions")
	}
	seen := make(map[int64]bool)
	for _, s := range sources {
		seen[s.ID] = true
	}
	if len(seen) < 2 || len(seen) > 100 || len(seen) != len(sources) {
		return bad("Choose 2–100 distinct documents")
	}
	// Keep receipt fingerprints compatible with older non-destructive merges.
	var payload any = sources
	if deleteSources {
		payload = []any{sources, true}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	key, err := mergeReceipt(deviceID(r), r.Header, encoded)
	if err != nil {
		return err
	}
	c := composition{refs: sources, receipt: key, deleteSources: deleteSources}
	return a.compose(w, &c)
}

type composeSource struct {
	id                  int64
	path, mime          string
	pages               int
	title, text         string
	ranges, corrections *string
}

const composeReady = `status='ready' AND NOT EXISTS(
	SELECT 1 FROM ocr_refresh WHERE document_id=documents.id AND requested_at IS NOT NULL
	AND state IN ('pending','staged'))`

// A queued library backfill needn't block editing. Only an explicit
// reprocessing request reserves a published revision.
func (a *app) composeSources(c *composition) ([]composeSource, error) {
	sources := make([]composeSource, len(c.refs))
	err := transaction(a.reads, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`SELECT path,mime,coalesce(pages,0),title,content,page_ranges,page_corrections,` +
			composeReady + " FROM documents WHERE id=?")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, item := range c.refs {
			s := &sources[i]
			s.id = item.ID
			var ready bool
			err := stmt.QueryRow(item.ID).Scan(&s.path, &s.mime, &s.pages, &s.title, &s.text, &s.ranges, &s.corrections, &ready)
			if errors.Is(err, sql.ErrNoRows) {
				return missing()
			}
			if err != nil {
				return err
			}
			if !ready {
				return fail(http.StatusConflict, "Wait for text extraction to finish.")
			}
			if revision(s.path, s.corrections) != item.Revision {
				return stale()
			}
			if s.mime != "application/pdf" && s.mime != "image/png" && s.mime != "image/jpeg" {
				return fail(422, "Only PDF, PNG and JPEG documents can be combined.")
			}
		}
		return nil
	})
	return sources, err
}

type transcript struct {
	text        string
	ranges      pageRanges
	corrections pageCorrections
	pages       int
}

func (t *transcript) combine(sources []composeSource, order []int) error {
	for _, s := range sources {
		body, ranges, err := selectPages(s.ranges, s.text, s.pages, order)
		if err != nil {
			return fail(422, "The saved OCR page map is inconsistent.")
		}
		t.ranges.appendPages(&t.text, t.pages, body, ranges)
		corrections, err := restoreCorrections(s.corrections, s.pages)
		if err != nil {
			return err
		}
		t.corrections.appendPages(corrections, t.pages, order)
		if order != nil {
			t.pages += len(order)
		} else {
			t.pages += s.pages
		}
		if t.pages > math.MaxUint32 {
			return errors.New("too many pages")
		}
	}
	if err := t.ranges.validate(t.text, t.pages); err != nil {
		return err
	}
	if order != nil && len(t.ranges) == 0 {
		return fail(422, "This PDF has incomplete OCR page boundaries. Its pages cannot be safely separated.")
	}
	return nil
}

func (a *app) compose(w http.ResponseWriter, c *composition) error {
	for _, s := range c.refs {
		if s.ID <= 0 || s.Revision == "" {
			return bad("Specify a document ID and file revision")
		}
	}
	// Once accepted, finish publication or cleanup even when the client
	// disconnects. A server shutdown still cancels pending model calls.
	ctx := a.models.root
	a.composition.Lock()
	defer a.composition.Unlock()
	if c.order == nil {
		prior, err := c.receipt.lookup(a.db)
		if err != nil {
			return err
		}
		if prior != nil {
			return prior.respond(a, w)
		}
	}
	sources, err := a.composeSources(c)
	if err != nil {
		return err
	}
	for i := range sources {
		s := &sources[i]
		if _, err := os.Stat(s.path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return missing()
			}
			return err
		}
		if s.mime != "application/pdf" {
			s.pages = 1
		} else if s.pages == 0 || c.order != nil || filepath.Dir(s.path) != filepath.Join(a.dir, "originals") {
			// Verify the physical count before a removal. The output length
			// alone cannot detect a stale imported page map.
			n, err := compositionPageCount(ctx, s.path)
			if err != nil {
				return err
			}
			if s.pages != 0 && s.pages != n {
				return fail(422, "The PDF page count differs from its OCR record.")
			}
			s.pages = n
		}
	}
	if c.order != nil {
		s := sources[0]
		if s.mime != "application/pdf" {
			return fail(422, "Only PDF pages can be edited.")
		}
		unchanged := len(c.order) == s.pages
		for i, n := range c.order {
			if n > s.pages {
				return bad("A page number exceeds the document length")
			}
			unchanged = unchanged && n == i+1
		}
		if unchanged {
			return a.one(w, s.id, false, http.StatusOK)
		}
	}
	result, err := a.saveComposition(ctx, sources, c)
	if err != nil {
		return err
	}
	if c.order != nil {
		return a.one(w, sources[0].id, false, http.StatusOK)
	}
	return result.respond(a, w)
}

type replacement struct {
	transcript
	name, path, title string
	hash              []byte
	metadataMS        float64
}

func (a *app) saveComposition(ctx context.Context, sources []composeSource, c *composition) (*outcome, error) {
	var change replacement
	if err := change.combine(sources, c.order); err != nil {
		return nil, err
	}
	var pending []string
	defer func() {
		for _, name := range pending {
			if err := a.discardUpload(name); err != nil {
				log.Printf("PDF file cleanup deferred to startup: %v", err)
			}
		}
	}()
	var err error
	change.name, change.path, err = a.composePDF(ctx, sources, c.order, change.pages, &pending)
	if err != nil {
		return nil, err
	}
	change.hash, err = fingerprint(change.path)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	change.title, err = a.client().title(ctx, change.text)
	if err != nil {
		log.Printf("PDF metadata generation failed: %v", err)
		return nil, fail(503, "Couldn’t generate a new title. Nothing was changed. Try again.")
	}
	change.metadataMS = elapsedMS(start)
	var id int64
	var retired string
	var replay *outcome
	err = transaction(a.db, func(tx *sql.Tx) error {
		if c.order == nil {
			prior, err := c.receipt.lookup(tx)
			if err != nil || prior != nil {
				replay = prior
				return err
			}
		}
		// The file and its title were prepared without a SQLite lock. A
		// deletion, explicit refresh or another writer may have won the race.
		for _, s := range sources {
			current, err := exists(tx, `SELECT 1 FROM documents WHERE id=? AND path=? AND content=?
				AND page_ranges IS ? AND page_corrections IS ? AND `+composeReady, s.id, s.path, s.text, s.ranges, s.corrections)
			if err != nil {
				return err
			}
			if !current {
				return stale()
			}
		}
		id, retired, err = a.publishComposition(tx, sources, c, &change)
		return err
	})
	if err != nil || replay != nil {
		return replay, err
	}
	// The first reservation is now the live PDF. Keep only intermediates
	// and any superseded working copy on the cleanup list.
	pending = pending[1:]
	if retired != "" {
		pending = append(pending, retired)
	}
	notify(a.wake)
	notify(a.collectionWake)
	notify(a.imageCleanup)
	var affected []int64
	if c.deleteSources {
		for _, s := range sources {
			affected = append(affected, s.id)
		}
	}
	a.finishFiles(append(affected, id)...)
	return &outcome{id: id, created: true}, nil
}
