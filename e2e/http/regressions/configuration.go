package regressions

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func defaultConfiguration(lib *runner.Library) {
	root := filepath.Join(lib.Root, "default configuration")
	path := filepath.Join(root, "config.yaml")
	template := check.Must(os.ReadFile("backend/config.example.yaml"))
	assertCreated := func() {
		info := check.Must(os.Lstat(path))
		check.That(info.Mode().IsRegular() && info.Mode().Perm() == 0600, "default config.yaml must be a private file")
		check.That(bytes.Equal(check.Must(os.ReadFile(path)), template), "generated config.yaml differs from the bundled example")
	}

	// Mistyped administrative commands must not create a new library.
	rejectedStartup(runner.Isolated(lib.Root, "--dir", root, "device", "list"))
	_, err := os.Stat(root)
	check.That(os.IsNotExist(err), "device list created a library")

	// The first server holds the writer lock. A second launch can create
	// and parse the defaults without opening the default listener.
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	check.OK(os.Remove(path))
	cmd := runner.Isolated(root)
	cmd.Env = append(cmd.Env, "LOOM_DATA="+lib.Backend.Root)
	check.That(strings.Contains(rejectedStartup(cmd), "exclusive Loom library lock"), "server failed to load the generated configuration")
	assertCreated()

	check.OK(os.Remove(path))
	out := check.Must(runner.Isolated(lib.Root, "--dir", root, "device", "list").Output())
	assertCreated()
	custom := append([]byte("# Local configuration\n"), template...)
	check.OK(os.WriteFile(path, custom, 0600))
	check.Expect(string(api.DeviceCommand(root, "list")), string(out), "device list with an existing config.yaml")
	check.That(bytes.Equal(check.Must(os.ReadFile(path)), custom), "existing config.yaml was overwritten")

	check.OK(os.Remove(path))
	check.OK(os.Symlink("missing.yaml", path))
	check.That(strings.Contains(rejectedStartup(runner.Isolated(root, "device", "list")), "config.yaml"), "dangling configuration link")
	check.Expect(check.Must(os.Readlink(path)), "missing.yaml", "preserved configuration link")
	_, err = os.Stat(filepath.Join(root, "missing.yaml"))
	check.That(os.IsNotExist(err), "created a file through a dangling configuration link")
}

func configuration(lib *runner.Library) {
	defaultConfiguration(lib)
	root := filepath.Join(lib.Root, "config-errors")
	check.OK(os.MkdirAll(root, 0700))

	for _, test := range []struct{ name, yaml string }{
		{"empty file", ""},
		{"null document", "null"},
		{"library override", "dir: ../other"},
		{"malformed", "inference: {api_key: hidden"},
		{"unknown field", "inference: {metadata: {modle: hidden}}"},
		{"duplicate key", "inference: {api_key: hidden, api_key: repeated}"},
		{"invalid type", "inference: {ocr: {concurrency: hidden}}"},
		{"multiple documents", "{}\n---\ninference: {api_key: hidden}"},
		{"invalid key", "inference: {api_key: hidden value}"},
		{"provider query", "inference:\n  url: http://127.0.0.1:0/v1?q=hidden"},
		{"concurrency", "inference: {ocr: {concurrency: 0}}"},
		{"dimensions", "inference: {embedding: {dimensions: 0}}"},
		{"score", "inference: {rerank: {score: hidden}}"},
		{"refresh port", "refresh: {port: 0}"},
	} {
		check.OK(os.WriteFile(filepath.Join(root, "config.yaml"), []byte(test.yaml), 0600))
		msg := rejectedStartup(runner.Isolated(root))
		check.That(strings.Contains(msg, "config.yaml"), "missing config.yaml diagnostic for %s", test.name)
		check.That(!strings.Contains(msg, "hidden"), "config.yaml value leaked for %s", test.name)
		check.That(string(check.Must(os.ReadFile(filepath.Join(root, "config.yaml")))) == test.yaml, "rewrote %s configuration", test.name)
	}

	// Run a real command from the directory containing the invalid YAML.
	// Only the explicit library's file should be consulted.
	cmd := runner.Isolated(root, "--dir", lib.Backend.Root, "device", "list")
	cmd.Env = append(cmd.Env, "LOOM_DATA="+root, "LOOM_INFERENCE_URL=invalid", "LOOM_OCR_CONCURRENCY=0")
	out := check.Must(cmd.Output())
	check.Expect(string(out), string(api.DeviceCommand(lib.Backend.Root, "list")), "explicit and working directory device lists")
	_, err := os.Stat(filepath.Join(root, "loom.sqlite"))
	check.That(os.IsNotExist(err), "unexpected database in misconfigured directory")

	// Empty strings deliberately override defaults. Omitted fields inherit them.
	app := runner.WithInference(filepath.Join(lib.Root, "yaml defaults"), Object{
		"url":       lib.Runtime.URL,
		"embedding": Object{"dimensions": 512, "id": "synthetic-v2", "query_prefix": "", "passage_prefix": "doc: "},
		"rerank":    Object{"model": "", "score": "logit"},
	})
	defer app.Stop()
	selected := check.Obj(app.JSON(settingsPath)["effective"])
	check.Expect(selected["ocr"], "minicpm-ocr", "omitted OCR model")
	check.Expect(selected["rerank"], Object{"model": "", "score": "logit"}, "disabled YAML reranker")
	embedding := check.Obj(selected["embedding"])
	check.Expect(embedding["query_prefix"], "", "cleared YAML query prefix")
	check.Expect(embedding["passage_prefix"], "doc: ", "YAML passage prefix")
	check.Expect(embedding["dimensions"], 512, "YAML embedding width")
	check.That(strings.HasPrefix(check.String(embedding["model_id"]), "synthetic-v2/prefix-"), "YAML embedding identity")
}
