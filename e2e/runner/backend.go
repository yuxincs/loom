// Package runner owns isolated backend processes, the client-independent
// scenario plan and the assertions shared by all three drivers.
package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
)

const APIPrefix = "/api/v1"

type Object = check.Object

func Address() string {
	l := check.Must(net.Listen("tcp4", "127.0.0.1:0"))
	defer l.Close()
	return l.Addr().String()
}

func CleanEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "LOOM_") })
}

func Binary() string {
	path := os.Getenv("LOOM_E2E_BINARY")
	check.That(filepath.IsAbs(path), "missing isolated backend binary")
	return path
}

func checkRoot(root string) {
	worker := os.Getenv("LOOM_E2E_WORKER")
	check.That(worker != "" && filepath.IsAbs(root), "missing isolated harness")
	relative := check.Must(filepath.Rel(worker, root))
	check.That(filepath.IsLocal(relative), "library outside the test sandbox")
}

func Isolated(root string, args ...string) *exec.Cmd {
	checkRoot(root)
	cmd := exec.Command(Binary(), args...)
	cmd.Dir = root
	cmd.Env = CleanEnv()
	return cmd
}

// WriteConfig also serves CLI-only checks that change providers while offline.
func WriteConfig(root string, config Object) {
	checkRoot(root)
	check.OK(os.MkdirAll(root, 0700))
	check.OK(os.WriteFile(filepath.Join(root, "config.yaml"), check.Must(yaml.Marshal(config)), 0600))
}

type Backend struct {
	Root, URL string
	HTTP      *http.Client
	settings  Object
	cmd       *exec.Cmd
	done      chan struct{}
}

func Start(root, inference string) *Backend {
	return WithInference(root, Object{"url": inference})
}

func WithInference(root string, inference Object) *Backend {
	return Configured(root, Object{"inference": inference})
}

func Configured(root string, settings Object) *Backend {
	b := &Backend{Root: root, settings: settings}
	b.Restart()
	return b
}

func StartWithTLS(root, inference string) (*Backend, string) {
	bind := Address()
	b := Configured(root, Object{
		"inference": Object{"url": inference},
		"https":     Object{"bind": bind, "cert": "cert.pem", "key": "key.pem"},
	})
	return b, "https://" + bind + APIPrefix
}

// Restart reopens the same test library with its original configuration.
// One deferred Stop covers all restarts, including after offline edits.
func (b *Backend) Restart() {
	b.Stop()
	root := b.Root
	workdir := root
	var args []string
	config := maps.Clone(b.settings)
	https, _ := config["https"].(Object)
	bind := Address()
	for bind == https["bind"] {
		bind = Address()
	}
	config["bind"] = bind
	path := filepath.Join(root, "synthetic-import")
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		// Relative paths in YAML must resolve against --dir, even from elsewhere.
		config["import_dir"] = "synthetic-import"
		workdir, args = filepath.Dir(root), []string{"--dir", root}
	}
	WriteConfig(root, config)

	cmd := Isolated(workdir, args...)
	log := check.Must(os.OpenFile(filepath.Join(root, "backend.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600))
	defer log.Close()
	cmd.Stderr = log
	check.OK(cmd.Start())
	b.URL, b.HTTP = "http://"+bind+APIPrefix, NewClient()
	b.cmd, b.done = cmd, make(chan struct{})
	go func() { _ = cmd.Wait(); close(b.done) }()
	ready := false
	defer func() {
		if !ready {
			b.Stop()
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case <-b.done:
			check.That(false, "backend exited during startup (%s): %s", cmd.ProcessState, b.Log())
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		r, err := b.HTTP.Do(b.Get("/metrics").WithContext(ctx))
		if err == nil {
			ready = r.StatusCode >= 200 && r.StatusCode < 300
			_ = r.Body.Close()
		}
		cancel()
		if ready {
			return
		}
		if time.Now().After(deadline) {
			check.That(false, "backend startup timed out: %s", b.Log())
		}
		select {
		case <-b.done:
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func NewClient() *http.Client {
	return &http.Client{Transport: &http.Transport{}, Timeout: 20 * time.Second}
}

func (b *Backend) PID() int { return b.cmd.Process.Pid }

func (b *Backend) Stop() {
	if b == nil || b.cmd == nil {
		return
	}
	b.HTTP.CloseIdleConnections()
	_ = b.cmd.Process.Kill()
	<-b.done
	b.cmd = nil
}

func (b *Backend) Log() string {
	data, _ := os.ReadFile(filepath.Join(b.Root, "backend.log"))
	return string(data)
}

func (b *Backend) Request(method, path string, body any) *http.Request {
	var data io.Reader
	if body != nil {
		data = bytes.NewReader(check.JSON(body))
	}
	req := check.Must(http.NewRequest(method, b.URL+path, data))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func (b *Backend) Get(path string) *http.Request { return b.Request("GET", path, nil) }

type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r Response) JSON() Object {
	return check.Decode[Object](r.Body)
}

func Do(client *http.Client, req *http.Request, expected int) Response {
	res := check.Must(client.Do(req))
	defer res.Body.Close()
	data := check.Must(io.ReadAll(res.Body))
	check.That(expected == 0 || res.StatusCode == expected, "%s %s: expected HTTP %d, got %d: %.2048s", req.Method, req.URL.Path, expected, res.StatusCode, data)
	return Response{res.StatusCode, res.Header, data}
}

func (b *Backend) Do(req *http.Request, expected int) Response { return Do(b.HTTP, req, expected) }

func (b *Backend) Send(method, path string, body any, status int) Object {
	res := b.Do(b.Request(method, path, body), status)
	if len(res.Body) == 0 {
		return nil
	}
	return res.JSON()
}

func (b *Backend) JSON(path string) Object { return b.Send("GET", path, nil, 200) }

func (b *Backend) SearchRequest(body any) *http.Request {
	return b.Request("POST", "/documents/search", body)
}

func (b *Backend) Search(body any) Object { return b.Do(b.SearchRequest(body), 200).JSON() }

// Metadata-only changes invalidate a cached detail even if the PDF is
// unchanged. Obtain the new detail version from an independent list request.
func (b *Backend) ExpectDetailChange(expected Object) {
	id := check.Int(expected["id"])
	list := b.JSON(fmt.Sprintf("/documents?ids=%d", id))
	docs := check.Rows(list["documents"])
	check.That(len(docs) == 1 && check.Int(docs[0]["id"]) == id && docs[0]["revision"] == expected["revision"], "unexpected list data after metadata change: %s", check.JSON(list))
	version := check.String(docs[0]["detail_revision"])
	check.That(version != expected["detail_revision"], "unchanged detail revision")
	expected["detail_revision"] = version
}

func (b *Backend) UploadRequest(doc fixtures.Document) *http.Request {
	var data bytes.Buffer
	w := multipart.NewWriter(&data)
	part := check.Must(w.CreateFormFile("file", doc.Name))
	check.Must(part.Write(doc.Bytes))
	check.OK(w.WriteField("title", doc.Title))
	check.OK(w.Close())
	req := check.Must(http.NewRequest("POST", b.URL+"/documents", &data))
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func (b *Backend) UploadDetail(doc fixtures.Document) Object {
	return b.Do(b.UploadRequest(doc), 201).JSON()
}

func (b *Backend) Upload(doc fixtures.Document) int64 { return check.Int(b.UploadDetail(doc)["id"]) }

func (b *Backend) Delete(id int64) {
	b.Send("DELETE", fmt.Sprintf("/documents/%d", id), nil, 204)
}

func (b *Backend) Wait(expected, timeoutSeconds int) {
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	interval := 50 * time.Millisecond
	if timeoutSeconds > 30 {
		interval = 500 * time.Millisecond
	}
	for {
		state := b.JSON("/documents?limit=100")
		docs := check.Rows(state["documents"])
		ready := len(docs) == expected
		for _, doc := range docs {
			if doc["status"] == "failed" {
				check.That(false, "document %v failed processing: %s", doc["id"], b.Log())
			}
			ready = ready && doc["status"] == "ready"
		}
		if ready && check.Int(state["total"]) == int64(expected) &&
			check.Int(state["indexed"]) == int64(expected) &&
			check.Int(state["total_chunks"]) >= int64(expected) &&
			state["total_chunks"] == state["indexed_chunks"] &&
			check.Int(b.JSON("/metrics")["pending_chunks"]) == 0 {
			return
		}
		if time.Now().After(deadline) {
			check.That(false, "processing timeout: %v/%d documents, %v/%v chunks indexed. %s", state["indexed"], expected, state["indexed_chunks"], state["total_chunks"], b.Log())
		}
		time.Sleep(interval)
	}
}

func Until(label string, condition func() bool) { UntilWithin(label, 15*time.Second, condition) }

func UntilWithin(label string, timeout time.Duration, condition func() bool) {
	deadline := time.Now().Add(timeout)
	for !condition() {
		check.That(time.Now().Before(deadline), "timeout waiting for %s", label)
		time.Sleep(50 * time.Millisecond)
	}
}
