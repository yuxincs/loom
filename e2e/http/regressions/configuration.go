package regressions

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func configuration(lib *runner.Library) {
	root := filepath.Join(lib.Root, "config-errors")
	check.OK(os.MkdirAll(root, 0700))
	// A legacy environment must neither select a library nor override --dir.
	cmd := exec.Command(runner.Binary())
	cmd.Dir = root
	cmd.Env = append(runner.CleanEnv(), "LOOM_DATA="+root)
	check.That(strings.Contains(rejectedStartup(cmd), "--dir"), "missing --dir diagnostic")
	check.That(strings.Contains(rejectedStartup(runner.Isolated(root)), "config.yaml"), "missing config.yaml diagnostic")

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
	}

	// Run a real command from the directory containing the invalid YAML.
	// Only the explicit library's file should be consulted.
	cmd = runner.Isolated(lib.Backend.Root, "device", "list")
	cmd.Dir = root
	cmd.Env = append(cmd.Env, "LOOM_DATA="+root, "LOOM_INFERENCE_URL=invalid", "LOOM_OCR_CONCURRENCY=0")
	out := check.Must(cmd.Output())
	check.Expect(string(out), string(api.DeviceCommand(lib.Backend.Root, "list")), "device list from explicit library")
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
