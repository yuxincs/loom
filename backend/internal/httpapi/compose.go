package httpapi

import (
	"net/http"

	"github.com/yuxincs/loom/backend/internal/document"
	"github.com/yuxincs/loom/backend/internal/jsonutil"
)

func (s *server) edit(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var fields jsonutil.Fields
	var revision string
	var pages []int
	if err := decodeJSON(r, &fields, false); err != nil || !fields.Read("revision", &revision) || !fields.Read("pages", &pages) {
		return bad("Expected a revision and page numbers")
	}
	result, err := s.lib.Documents.Edit(document.Source{ID: id, Revision: revision}, pages)
	if err != nil {
		return err
	}
	return writeOutcome(w, result)
}

func (s *server) merge(w http.ResponseWriter, r *http.Request) error {
	var fields jsonutil.Fields
	var refs []jsonutil.Fields
	var deleteSources bool
	if err := decodeJSON(r, &fields, false); err != nil || !fields.Read("sources", &refs) ||
		(fields["delete_sources"] != nil && !fields.Read("delete_sources", &deleteSources)) {
		return bad("Expected documents and their revisions")
	}
	sources := make([]document.Source, len(refs))
	for i, ref := range refs {
		if !ref.Read("id", &sources[i].ID) || !ref.Read("revision", &sources[i].Revision) {
			return bad("Expected documents and their revisions")
		}
	}
	selection, err := document.NewMergeSelection(sources)
	if err != nil {
		return err
	}
	key, err := uploadKey(r)
	if err != nil {
		return err
	}
	if key == nil {
		return bad("Missing Idempotency-Key")
	}
	result, err := s.lib.Documents.Merge(selection, deleteSources, *key)
	if err != nil {
		return err
	}
	return writeOutcome(w, result)
}
