package httpapi

import "net/http"

func (s *server) writeDocument(w http.ResponseWriter, id int64, status int) error {
	doc, err := s.lib.Documents.Get(id)
	if err != nil {
		return err
	}
	return writeJSON(w, status, doc)
}

func (s *server) detail(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return s.writeDocument(w, id, http.StatusOK)
}

func (s *server) deleteDocument(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err = s.lib.Documents.Delete(id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) reprocess(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	params, err := documentQuery(r, "revision")
	if err != nil {
		return err
	}
	if err = s.lib.Refresh.Request(id, requestedRevision(params)); err != nil {
		return err
	}
	return s.writeDocument(w, id, http.StatusAccepted)
}
