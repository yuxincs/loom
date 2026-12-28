package web

import (
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/yuxincs/loom/e2e/internal/check"
)

// Webhooks supplies two disposable destinations for the browser diagnostics.
// The archive rejects each new ID once so the UI must retry the same delivery.
func Webhooks() (map[string]string, func()) {
	var seen sync.Map
	mux := http.NewServeMux()
	mux.HandleFunc("POST /archive", func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Loom-Delivery")
		if _, retry := seen.LoadOrStore(id, true); !retry || id == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /inbox", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	targets := check.Object{
		"archive": check.Object{"url": server.URL + "/archive"},
		"inbox":   check.Object{"url": server.URL + "/inbox"},
	}
	return map[string]string{"LOOM_WEBHOOKS": string(check.JSON(targets))}, server.Close
}
