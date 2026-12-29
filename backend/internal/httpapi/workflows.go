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
		!fields.Read("action", &action) || !action.Read("type", &d.Action.Type) {
		return bad("Expected a workflow name, trigger, action and enabled flag")
	}
	// Only the trusted local UI can introduce a URL or signing key. Device
	// tokens may still toggle workflows using the current receiver reference.
	if deviceID(r) != 0 && (action["url"] != nil || action["secret"] != nil) {
		return fail(http.StatusForbidden, "Configure webhook URLs and signing in the local web app")
	}
	if action["secret"] != nil {
		if !action.Read("secret", &d.Action.Secret) {
			return bad("Expected a signing secret")
		}
		delete(action, "secret")
	}
	hasURL := action.Read("url", &d.Action.URL) && d.Action.URL != ""
	hasTarget := action.Read("target", &d.Action.Target) && d.Action.Target != ""
	if len(action) != 2 || hasURL == hasTarget || (r.Method == http.MethodPost && !hasURL) {
		return bad("Enter a webhook URL or keep the current receiver when editing")
	}
	return saveDefinition(w, r, s.lib.Workflows.Save, d)
}
