package httpapi

import (
	"net/http"
	"strconv"

	"github.com/yuxincs/loom/backend/internal/collections"
)

func (s *server) collections(w http.ResponseWriter, r *http.Request) error {
	items, err := s.lib.Collections.List(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"collections": items})
}

func (s *server) saveCollection(w http.ResponseWriter, r *http.Request) error {
	var input struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if err := decodeJSON(r, &input, true); err != nil || input.Name == nil {
		return bad("Expected a collection name and optional description")
	}
	def, err := collections.NewDefinition(*input.Name, input.Description)
	if err != nil {
		return err
	}
	var id *int64
	status := http.StatusCreated
	if r.Method == http.MethodPut {
		value, err := pathID(r)
		if err != nil {
			return err
		}
		id = &value
		status = http.StatusOK
	}
	item, err := s.lib.Collections.Save(id, def)
	if err != nil {
		return err
	}
	return writeJSON(w, status, item)
}

func (s *server) deleteCollection(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := s.lib.Collections.Delete(id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) membership(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	doc, err := strconv.ParseInt(r.PathValue("documentId"), 10, 64)
	if err != nil {
		return bad("Invalid ID")
	}
	if err := s.lib.Collections.SetMembership(id, doc, r.Method == http.MethodPut); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
