package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type failure struct {
	status int
	detail string
}

func (e *failure) Error() string        { return e.detail }
func fail(status int, msg string) error { return &failure{status, msg} }
func bad(msg string) error              { return fail(400, msg) }
func missing() error                    { return fail(404, "Document not found") }

func writeJSON(w http.ResponseWriter, status int, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
	return nil
}

func decodeJSON(r *http.Request, v any, strict bool) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	isJSON := media == "application/json" || strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json")
	if err != nil || !isJSON {
		return errors.New("Expected JSON")
	}
	d := json.NewDecoder(r.Body)
	if strict {
		d.DisallowUnknownFields()
	}
	if err = d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("Expected one JSON value")
	}
	return nil
}

func respondError(w http.ResponseWriter, err error) {
	var f *failure
	if !errors.As(err, &f) {
		if errors.Is(err, context.DeadlineExceeded) {
			f = &failure{503, "Search timed out. Please retry."}
		} else {
			log.Printf("Document operation failed: %v", err)
			f = &failure{500, "Document operation failed"}
		}
	}
	_ = writeJSON(w, f.status, map[string]string{"detail": f.detail})
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, bad("Invalid ID")
	}
	return id, nil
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

func (a *app) authorize(r *http.Request, local bool) (int64, error) {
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
		secret, ok := strings.CutPrefix(token, "loom_")
		if strings.EqualFold(scheme, "Bearer") && ok && len(secret) == 64 {
			if _, err := hex.DecodeString(secret); err == nil {
				digest := sha256.Sum256([]byte(token))
				var id int64
				err = a.reads.QueryRowContext(r.Context(), "SELECT id FROM device_tokens WHERE token_hash=?", digest[:]).Scan(&id)
				if !errors.Is(err, sql.ErrNoRows) {
					if r.Method == http.MethodPost && r.URL.Path == "/documents/search" {
						return id, searchError(r.Context(), err)
					}
					return id, err
				}
			}
		}
	}
	return 0, fail(401, "Device token required")
}

type endpointHandler func(http.ResponseWriter, *http.Request) error

func (a *app) routes() *http.ServeMux {
	// Resolve a path before looking up a method. In particular, OPTIONS on
	// /documents/search or /documents/merge must never inherit /{id} methods.
	mux := http.NewServeMux()
	for path, methods := range map[string]map[string]endpointHandler{
		"/documents":                               {"GET": a.list, "POST": a.upload},
		"/documents/search":                        {"POST": a.search},
		"/documents/merge":                         {"POST": a.merge},
		"/documents/{id}/pages":                    {"PUT": a.edit},
		"/documents/{id}/reprocess":                {"POST": a.reprocess},
		"/documents/{id}":                          {"GET": a.detail, "DELETE": a.deleteDocument},
		"/documents/{id}/file":                     {"GET": a.download},
		"/documents/{id}/thumbnail":                {"GET": a.thumbnail},
		"/documents/{id}/images/{imageId}":         {"GET": a.getImage},
		"/settings/models":                         {"GET": a.getSettings, "PUT": a.setSettings},
		"/metrics":                                 {"GET": a.metrics},
		"/metrics/search":                          {"POST": a.recordSearch},
		"/collections":                             {"GET": a.collections, "POST": a.saveCollection},
		"/collections/{id}":                        {"PUT": a.saveCollection, "DELETE": a.deleteCollection},
		"/collections/{id}/documents/{documentId}": {"PUT": a.membership, "DELETE": a.membership},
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
			if path == "/settings/models" || path == "/documents/search" {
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
// device port has no fallback to development files or Swagger assets.
func (a *app) handler(api http.Handler, local bool) http.Handler {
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
		id, err := a.authorize(r, local)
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

// The development listener serves built files without listing directories.
func serveAsset(w http.ResponseWriter, r *http.Request, dir, name string) {
	file, err := os.OpenInRoot(dir, name)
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

type listeners struct {
	local, mobile net.Listener
	config        *tls.Config
}

func (l listeners) close() {
	if l.local != nil {
		_ = l.local.Close()
	}
	if l.mobile != nil {
		_ = l.mobile.Close()
	}
}

func bindListeners() (listeners, error) {
	var l listeners
	bind := env("LOOM_BIND", "127.0.0.1:8020")
	if port, ok := strings.CutPrefix(bind, "localhost:"); ok {
		bind = "127.0.0.1:" + port
	}
	addr, err := netip.ParseAddrPort(bind)
	if err != nil {
		return l, errors.New("Expected a loopback address and port for LOOM_BIND")
	}
	if !addr.Addr().IsLoopback() {
		return l, errors.New("LOOM_BIND must use loopback. Use LOOM_HTTPS_BIND with a certificate and key for device access.")
	}
	mobile, haveMobile := os.LookupEnv("LOOM_HTTPS_BIND")
	cert, haveCert := os.LookupEnv("LOOM_TLS_CERT")
	key, haveKey := os.LookupEnv("LOOM_TLS_KEY")
	if haveMobile || haveCert || haveKey {
		if !haveMobile || !haveCert || !haveKey {
			return l, errors.New("Device access requires LOOM_HTTPS_BIND, LOOM_TLS_CERT and LOOM_TLS_KEY together")
		}
		if _, err = netip.ParseAddrPort(mobile); err != nil {
			return l, errors.New("Expected an IP address and port for LOOM_HTTPS_BIND")
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return l, fmt.Errorf("Read the Loom TLS certificate chain and private key: %w", err)
		}
		l.config = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		l.mobile, err = net.Listen("tcp", mobile)
		if err != nil {
			return l, fmt.Errorf("Bind LOOM_HTTPS_BIND: %w", err)
		}
	}
	l.local, err = net.Listen("tcp", addr.String())
	if err != nil {
		l.close()
		return l, fmt.Errorf("Bind LOOM_BIND: %w", err)
	}
	return l, nil
}

func (a *app) serve(ctx context.Context, l listeners) error {
	api := a.routes()
	done := make(chan error, 2)
	var servers []*http.Server
	for _, listener := range []net.Listener{l.local, l.mobile} {
		if listener == nil {
			continue
		}
		local := listener == l.local
		s := &http.Server{
			Handler:           a.handler(api, local),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       90 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}
		if !local {
			s.TLSConfig = l.config
		}
		servers = append(servers, s)
		go func() {
			if local {
				done <- s.Serve(listener)
			} else {
				done <- s.ServeTLS(listener, "", "")
			}
		}()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-done:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		if s.Shutdown(shutdown) != nil {
			_ = s.Close()
		}
	}
	return err
}
