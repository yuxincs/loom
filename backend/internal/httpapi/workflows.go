package httpapi

import (
	"net/http"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
	"github.com/yuxincs/loom/backend/internal/workflow"
)

func (s *server) workflows(w http.ResponseWriter, r *http.Request) error {
	list, err := s.lib.Workflows.List(r.Context())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, list)
}

func (s *server) saveWorkflow(w http.ResponseWriter, r *http.Request) error {
	var fields, action jsonutil.Fields
	var d workflow.Definition
	if err := decodeJSON(r, &fields, false); err != nil || len(fields) != 4 ||
		!fields.Read("name", &d.Name) || !fields.Read("trigger", &d.Trigger) || !fields.Read("enabled", &d.Enabled) ||
		!fields.Read("action", &action) || len(action) != 2 || !action.Read("type", &d.Action.Type) || !action.Read("target", &d.Action.Target) {
		return bad("Expected a workflow name, trigger, action and enabled flag")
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
	item, err := s.lib.Workflows.Save(id, d)
	if err != nil {
		return err
	}
	return writeJSON(w, status, item)
}

func (s *server) deleteWorkflow(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err = s.lib.Workflows.Delete(id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) retryWorkflow(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err = s.lib.Workflows.Retry(id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
