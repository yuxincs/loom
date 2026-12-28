package httpapi

import (
	"encoding/json"
	"net/http"
)

func (s *server) getSettings(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, http.StatusOK, s.lib.Models.View())
}

func (s *server) setSettings(w http.ResponseWriter, r *http.Request) error {
	var raw json.RawMessage
	if err := decodeJSON(r, &raw, false); err != nil {
		return bad("Expected model settings as JSON")
	}
	view, err := s.lib.SetModels(raw)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, view)
}
