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
	return saveDefinition(w, r, s.lib.Workflows.Save, d)
}
