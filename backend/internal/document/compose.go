package document

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/yuxincs/loom/backend/internal/db"
	"github.com/yuxincs/loom/backend/internal/duplicates"
	"github.com/yuxincs/loom/backend/internal/files"
	"github.com/yuxincs/loom/backend/internal/metrics"
	"github.com/yuxincs/loom/backend/internal/pages"
	"github.com/yuxincs/loom/backend/internal/problem"
)

// Source pins an edit or merge to the document revision the caller saw.
// The JSON representation is part of the persisted merge fingerprint.
type Source struct {
	ID       int64  `json:"id"`
	Revision string `json:"revision"`
}

type composition struct {
	refs          []Source
	order         []int // nil for a merge
	receipt       *receipt
	deleteSources bool
}

// Edit keeps the selected pages in order without rerunning OCR.
func (s *Service) Edit(source Source, order []int) (*Outcome, error) {
	seen := make(map[int]bool)
	for _, p := range order {
		if p <= 0 || p > math.MaxUint32 || seen[p] {
			return nil, problem.New(problem.Invalid, "Keep at least one page and select each page only once")
		}
		seen[p] = true
	}
	if len(seen) == 0 {
		return nil, problem.New(problem.Invalid, "Keep at least one page and select each page only once")
	}
	return s.compose(&composition{refs: []Source{source}, order: order})
}

// MergeSelection keeps the input order and prevents mutation after validation.
type MergeSelection struct {
	sources []Source
}

var errMergeSelection = problem.New(problem.Invalid, "Choose 2–100 distinct documents")

// NewMergeSelection checks the selection before a request key is required.
// Individual IDs and revisions are validated when the operation starts.
func NewMergeSelection(sources []Source) (MergeSelection, error) {
	if len(sources) < 2 || len(sources) > 100 {
		return MergeSelection{}, errMergeSelection
	}
	seen := make(map[int64]bool, len(sources))
	for _, src := range sources {
		if seen[src.ID] {
			return MergeSelection{}, errMergeSelection
		}
		seen[src.ID] = true
	}
	return MergeSelection{sources: slices.Clone(sources)}, nil
}

// Merge combines the selected documents and optionally removes the inputs
// in the same transaction that publishes the new document.
func (s *Service) Merge(selection MergeSelection, deleteSources bool, key RequestKey) (*Outcome, error) {
	if selection.sources == nil {
		return nil, errMergeSelection
	}
	rec, err := mergeReceipt(key, selection.sources, deleteSources)
	if err != nil {
		return nil, err
	}
	return s.compose(&composition{refs: selection.sources, receipt: rec, deleteSources: deleteSources})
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
func (s *Service) composeSources(c *composition) ([]composeSource, error) {
	sources := make([]composeSource, len(c.refs))
	err := db.Transaction(s.deps.Reads, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`SELECT path,mime,coalesce(pages,0),title,content,page_ranges,page_corrections,` +
			composeReady + " FROM documents WHERE id=?")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, item := range c.refs {
			src := &sources[i]
			src.id = item.ID
			var ready bool
			err := stmt.QueryRow(item.ID).Scan(&src.path, &src.mime, &src.pages, &src.title, &src.text, &src.ranges, &src.corrections, &ready)
			if errors.Is(err, sql.ErrNoRows) {
				return problem.ErrMissing
			}
			if err != nil {
				return err
			}
			if !ready {
				return problem.New(problem.Conflict, "Wait for text extraction to finish.")
			}
			if files.Revision(src.path, src.corrections) != item.Revision {
				return problem.ErrStale
			}
			if src.mime != "application/pdf" && src.mime != "image/png" && src.mime != "image/jpeg" {
				return problem.New(problem.Unprocessable, "Only PDF, PNG and JPEG documents can be combined.")
			}
		}
		return nil
	})
	return sources, err
}

type transcript struct {
	text        string
	ranges      pages.Ranges
	corrections pages.Corrections
	pages       int
}

func (t *transcript) combine(sources []composeSource, order []int) error {
	for _, src := range sources {
		body, ranges, err := pages.Select(src.ranges, src.text, src.pages, order)
		if err != nil {
			return problem.New(problem.Unprocessable, "The saved OCR page map is inconsistent.")
		}
		t.ranges.AppendPages(&t.text, t.pages, body, ranges)
		corrections, err := pages.RestoreCorrections(src.corrections, src.pages)
		if err != nil {
			return err
		}
		t.corrections.AppendPages(corrections, t.pages, order)
		if order != nil {
			t.pages += len(order)
		} else {
			t.pages += src.pages
		}
		if t.pages > math.MaxUint32 {
			return errors.New("too many pages")
		}
	}
	if err := t.ranges.Validate(t.text, t.pages); err != nil {
		return err
	}
	if order != nil && len(t.ranges) == 0 {
		return problem.New(problem.Unprocessable, "This PDF has incomplete OCR page boundaries. Its pages cannot be safely separated.")
	}
	return nil
}

func (s *Service) compose(c *composition) (*Outcome, error) {
	for _, src := range c.refs {
		if src.ID <= 0 || src.Revision == "" {
			return nil, problem.New(problem.Invalid, "Specify a document ID and file revision")
		}
	}
	// Read the published revision before another composition can change it.
	// This includes no-op edits and replays of previously completed merges.
	s.composition.Lock()
	defer s.composition.Unlock()
	result, err := s.applyComposition(s.deps.Root, c)
	if err != nil {
		return nil, err
	}
	return s.resolve(result)
}

// Once accepted, finish publication or cleanup even when the client
// disconnects. A server shutdown still cancels pending model calls.
func (s *Service) applyComposition(ctx context.Context, c *composition) (*writeResult, error) {
	if c.order == nil {
		prior, err := c.receipt.lookup(s.deps.DB)
		if err != nil {
			return nil, err
		}
		if prior != nil {
			return prior, nil
		}
	}
	sources, err := s.composeSources(c)
	if err != nil {
		return nil, err
	}
	for i := range sources {
		src := &sources[i]
		if _, err := os.Stat(src.path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, problem.ErrMissing
			}
			return nil, err
		}
		if src.mime != "application/pdf" {
			src.pages = 1
		} else if src.pages == 0 || c.order != nil || filepath.Dir(src.path) != filepath.Join(s.deps.Dir, "originals") {
			// Verify the physical count before a removal. The output length
			// alone cannot detect a stale imported page map.
			n, err := compositionPageCount(ctx, src.path)
			if err != nil {
				return nil, err
			}
			if src.pages != 0 && src.pages != n {
				return nil, problem.New(problem.Unprocessable, "The PDF page count differs from its OCR record.")
			}
			src.pages = n
		}
	}
	if c.order != nil {
		src := sources[0]
		if src.mime != "application/pdf" {
			return nil, problem.New(problem.Unprocessable, "Only PDF pages can be edited.")
		}
		unchanged := len(c.order) == src.pages
		for i, n := range c.order {
			if n > src.pages {
				return nil, problem.New(problem.Invalid, "A page number exceeds the document length")
			}
			unchanged = unchanged && n == i+1
		}
		if unchanged {
			return &writeResult{id: src.id}, nil
		}
	}
	return s.saveComposition(ctx, sources, c)
}

type replacement struct {
	transcript
	name, path, title string
	hash              []byte
	metadataMS        float64
}

func (s *Service) saveComposition(ctx context.Context, sources []composeSource, c *composition) (*writeResult, error) {
	var change replacement
	if err := change.combine(sources, c.order); err != nil {
		return nil, err
	}
	var pending []string
	defer func() {
		for _, name := range pending {
			if err := s.deps.Files.Discard(name); err != nil {
				log.Printf("PDF file cleanup deferred to startup: %v", err)
			}
		}
	}()
	var err error
	change.name, change.path, err = s.composePDF(ctx, sources, c.order, change.pages, &pending)
	if err != nil {
		return nil, err
	}
	change.hash, err = duplicates.Fingerprint(change.path)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	change.title, err = s.deps.Models.Client().Title(ctx, change.text)
	if err != nil {
		log.Printf("PDF metadata generation failed: %v", err)
		return nil, problem.New(problem.Unavailable, "Couldn’t generate a new title. Nothing was changed. Try again.")
	}
	change.metadataMS = metrics.ElapsedMS(start)
	var id int64
	var retired string
	var replay *writeResult
	err = db.Transaction(s.deps.DB, func(tx *sql.Tx) error {
		if c.order == nil {
			prior, err := c.receipt.lookup(tx)
			if err != nil || prior != nil {
				replay = prior
				return err
			}
		}
		// The file and its title were prepared without a SQLite lock. A
		// deletion, explicit refresh or another writer may have won the race.
		for _, src := range sources {
			current, err := db.Exists(tx, `SELECT 1 FROM documents WHERE id=? AND path=? AND content=?
				AND page_ranges IS ? AND page_corrections IS ? AND `+composeReady, src.id, src.path, src.text, src.ranges, src.corrections)
			if err != nil {
				return err
			}
			if !current {
				return problem.ErrStale
			}
		}
		id, retired, err = s.publishComposition(tx, sources, c, &change)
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
	s.deps.WakeIndex()
	s.deps.WakeCollections()
	s.deps.WakeImages()
	var affected []int64
	if c.deleteSources {
		for _, src := range sources {
			affected = append(affected, src.id)
		}
	}
	s.deps.Files.Finish(append(affected, id)...)
	return &writeResult{id: id, created: c.order == nil}, nil
}
