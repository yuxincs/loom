// Package httpapi serves the local and device APIs for a document library.
package httpapi

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yuxincs/loom"
	"github.com/yuxincs/loom/backend/internal/document"
	"github.com/yuxincs/loom/backend/internal/library"
)

type server struct {
	lib    *library.Library
	render chan struct{}
}

type principal struct{}

func deviceID(r *http.Request) int64 { id, _ := r.Context().Value(principal{}).(int64); return id }

func localHost(host string) bool {
	for _, name := range []string{"localhost", "127.0.0.1", "[::1]"} {
		if name == host {
			return true
		}
		if port, ok := strings.CutPrefix(host, name+":"); ok {
			_, err := strconv.ParseUint(port, 10, 16)
			return err == nil
		}
	}
	return false
}

func (s *server) authorize(r *http.Request, local bool) (int64, error) {
	if local && !localHost(r.Host) {
		return 0, fail(403, "Request not allowed")
	}
	for _, site := range r.Header.Values("Sec-Fetch-Site") {
		if strings.EqualFold(site, "cross-site") {
			return 0, fail(403, "Request not allowed")
		}
	}
	values := r.Header.Values("Authorization")
	r.Header.Del("Authorization")
	if local && len(values) == 0 {
		return 0, nil
	}
	if len(values) == 1 {
		scheme, value, _ := strings.Cut(values[0], " ")
		token := strings.TrimLeft(value, " ")
		if strings.EqualFold(scheme, "Bearer") {
			id, err := s.lib.Devices.Lookup(r.Context(), token)
			if id != 0 || err != nil {
				if r.Method == http.MethodPost && r.URL.Path == "/documents/search" {
					return id, document.SearchError(r.Context(), err)
				}
				return id, err
			}
		}
	}
	return 0, fail(401, "Device token required")
}

type endpointHandler func(http.ResponseWriter, *http.Request) error

func (s *server) routes() *http.ServeMux {
	// Resolve a path before looking up a method. In particular, OPTIONS on
	// /documents/search or /documents/merge must never inherit /{id} methods.
	mux := http.NewServeMux()
	for path, methods := range map[string]map[string]endpointHandler{
		"/documents":                               {"GET": s.list, "POST": s.upload},
		"/documents/search":                        {"POST": s.search},
		"/documents/merge":                         {"POST": s.merge},
		"/documents/{id}/pages":                    {"PUT": s.edit},
		"/documents/{id}/reprocess":                {"POST": s.reprocess},
		"/documents/{id}":                          {"GET": s.detail, "DELETE": noContentByID(s.lib.Documents.Delete)},
		"/documents/{id}/file":                     {"GET": s.download},
		"/documents/{id}/thumbnail":                {"GET": s.thumbnail},
		"/documents/{id}/images/{imageId}":         {"GET": s.getImage},
		"/settings/models":                         {"GET": s.getSettings, "PUT": s.setSettings},
		"/workflows":                               {"GET": s.workflows, "POST": s.saveWorkflow},
		"/workflows/{id}":                          {"PUT": s.saveWorkflow, "DELETE": noContentByID(s.lib.Workflows.Delete)},
		"/workflows/{id}/retry":                    {"POST": noContentByID(s.lib.Workflows.Retry)},
		"/metrics":                                 {"GET": s.metrics},
		"/metrics/search":                          {"POST": s.recordSearch},
		"/collections":                             {"GET": s.collections, "POST": s.saveCollection},
		"/collections/{id}":                        {"PUT": s.saveCollection, "DELETE": noContentByID(s.lib.Collections.Delete)},
		"/collections/{id}/documents/{documentId}": {"PUT": s.membership, "DELETE": s.membership},
	} {
		if get, ok := methods["GET"]; ok {
			methods["HEAD"] = get
		}
		allowed := strings.Join(slices.Sorted(maps.Keys(methods)), ", ")
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			handle := methods[r.Method]
			if handle == nil {
				w.Header().Set("Allow", allowed)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var limit int64 = 33 << 20
			if path == "/settings/models" || path == "/documents/search" || strings.HasPrefix(path, "/workflows") {
				limit = 64 << 10
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			if err := handle(w, r); err != nil {
				respondError(w, err)
			}
		})
	}
	return mux
}

// Both API versions share one handler and authentication policy. The TLS
// device port serves neither the web app nor the public documentation.
func (s *server) handler(api http.Handler, local bool) http.Handler {
	router := http.NewServeMux()
	protected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		ctx := r.Context()
		if r.Method == http.MethodPost && r.URL.Path == "/documents/search" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 1600*time.Millisecond)
			defer cancel()
			deadline, _ := ctx.Deadline()
			controller := http.NewResponseController(w)
			if controller.SetReadDeadline(deadline) == nil {
				defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
			}
			r = r.WithContext(ctx)
		}
		id, err := s.authorize(r, local)
		if err != nil {
			if f, ok := err.(*failure); ok && f.status == 401 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="Loom"`)
			}
			respondError(w, err)
			return
		}
		api.ServeHTTP(w, r.WithContext(context.WithValue(ctx, principal{}, id)))
	})
	for _, prefix := range []string{"/api", "/api/v1"} {
		router.Handle(prefix+"/", http.StripPrefix(prefix, protected))
	}
	if local {
		router.Handle("GET /docs", http.RedirectHandler("/docs/", http.StatusPermanentRedirect))
		router.HandleFunc("GET /docs/", func(w http.ResponseWriter, r *http.Request) {
			name := strings.TrimPrefix(r.URL.Path, "/docs/")
			switch name {
			case "":
				name = "index.html"
			case "index.html", "core.json", "swagger-ui.css", "swagger-ui-bundle.js", "LICENSE":
			default:
				http.NotFound(w, r)
				return
			}
			serveAsset(w, r, "api/dist", name)
		})
		router.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			name := strings.TrimPrefix(r.URL.Path, "/")
			if name == "" || strings.HasSuffix(name, "/") {
				name += "index.html"
			}
			serveAsset(w, r, "frontend/dist", name)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		router.ServeHTTP(w, r)
	})
}

// Only the loopback listener serves web assets. Never list directories.
func serveAsset(w http.ResponseWriter, r *http.Request, dir, name string) {
	file, err := loom.OpenAsset(dir, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, name, st.ModTime(), file)
}
