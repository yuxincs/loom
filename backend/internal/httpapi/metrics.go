package httpapi

import (
	"net/http"
)

func (s *server) metrics(w http.ResponseWriter, r *http.Request) error {
	snapshot, err := s.lib.Metrics.Snapshot(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, snapshot)
}

func (s *server) recordSearch(w http.ResponseWriter, r *http.Request) error {
	var payload map[string]*float64
	err := decodeJSON(r, &payload, true)
	ms := payload["duration_ms"]
	if err != nil || len(payload) != 1 || ms == nil || *ms < 0 || *ms > 1800000 {
		return bad("Expected only duration_ms between 0 and 1800000")
	}
	if err = s.lib.Metrics.RecordSearch(*ms); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
