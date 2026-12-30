package regressions

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func routeRequest(method, address string) *http.Request {
	return check.Must(http.NewRequest(method, address, nil))
}

// Web runs bundle the public build alongside the shared fixture executable.
// HTTP-only runs exercise the development server without requiring Node.
func bundledWeb() bool {
	_, err := os.Stat(filepath.Join(filepath.Dir(runner.Binary()), "frontend/dist/index.html"))
	if os.IsNotExist(err) {
		return false
	}
	check.OK(err)
	return true
}

// Probe each route without mutating the library. The Allow header is checked
// against the public schema, excluding the implicit HEAD that accompanies GET.
func checkRoutes(app *runner.Backend, base, path string, item Object) {
	suffix, ok := strings.CutPrefix(path, runner.APIPrefix)
	check.That(ok && strings.HasPrefix(suffix, "/"), "expected versioned Core API path %s", path)
	parts := strings.Split(suffix, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "{") {
			parts[i] = "1"
		}
	}
	var expected []string
	for method, op := range item {
		entry, _ := op.(Object)
		if _, ok := entry["operationId"].(string); ok {
			expected = append(expected, strings.ToUpper(method))
		}
	}
	slices.Sort(expected)
	for _, prefix := range []string{runner.APIPrefix, "/api"} {
		url := base + prefix + strings.Join(parts, "/")
		r := direct(app, routeRequest("OPTIONS", url), 405)
		var methods []string
		for _, allowed := range r.Header.Values("Allow") {
			for m := range strings.SplitSeq(allowed, ",") {
				if m = strings.TrimSpace(m); m != "HEAD" {
					methods = append(methods, m)
				}
			}
		}
		slices.Sort(methods)
		check.Expect(methods, expected, "allowed methods on "+url)
	}
}

func routes(app *runner.Backend) {
	docs := filepath.Join(app.Root, "api/dist")
	check.OK(os.MkdirAll(docs, 0700))
	public := check.Must(os.ReadFile("api/core.json"))
	check.OK(os.WriteFile(filepath.Join(docs, "core.json"), public, 0600))
	check.OK(os.WriteFile(filepath.Join(docs, "ai.json"), []byte(`{"stale":true}`), 0600))
	base := strings.TrimSuffix(app.URL, runner.APIPrefix)
	get := func(path string, status int) runner.Response {
		return direct(app, routeRequest("GET", base+path), status)
	}
	schema := get("/docs/core.json", 200).JSON()
	assets := filepath.Join(app.Root, "frontend/dist/assets")
	check.OK(os.MkdirAll(assets, 0700))
	check.OK(os.WriteFile(filepath.Join(assets, "app.js"), []byte("/* synthetic asset */"), 0600))
	if bundledWeb() {
		get("/assets/app.js", 404) // No fallback to unbundled files in the working directory.
	} else {
		get("/assets/app.js", 200)
	}
	get("/assets/", 404)
	get("/assets", 404)
	check.Expect(schema, check.Decode[Object](public), "public API schema")
	check.That(strings.HasPrefix(check.String(check.Obj(schema["info"])["version"]), "4."), "unexpected public version")
	paths := check.Obj(schema["paths"])
	operation := check.Obj(check.Obj(paths["/api/v1/documents/search"])["post"])
	request := check.Obj(operation["requestBody"])
	check.That(operation["operationId"] == "searchDocuments" && request["required"] == true, "missing search operation")
	media := check.Obj(check.Obj(request["content"])["application/json"])
	body := check.Obj(media["schema"])
	if ref, ok := body["$ref"].(string); ok {
		body = schema
		for k := range strings.SplitSeq(strings.TrimPrefix(ref, "#/"), "/") {
			body = check.Obj(body[k])
		}
	}
	check.Expect(body["required"], []string{"q"}, "required search parameters")
	query := check.Obj(check.Obj(body["properties"])["q"])
	check.Expect(query["maxLength"], 256, "search query length")
	operations := Object{}
	for path, entry := range paths {
		item := check.Obj(entry)
		checkRoutes(app, base, path, item)
		for method, value := range item {
			op, _ := value.(Object)
			id, ok := op["operationId"].(string)
			if !ok {
				continue
			}
			var parameters []string
			if raw, exists := op["parameters"]; exists {
				for _, param := range check.Rows(raw) {
					name := check.String(param["name"])
					if param["required"] == true {
						name += "!"
					}
					parameters = append(parameters, name)
				}
			}
			slices.Sort(parameters)
			check.That(operations[id] == nil, "repeated operation %s", id)
			operations[id] = fmt.Sprintf("%s %s (%s)", strings.ToUpper(method), path, strings.Join(parameters, ", "))
		}
	}
	snapshot("library", "public_v4_operations", operations)
	list := "/documents?sort=title&limit=2"
	old := get("/api"+list, 200)
	check.Expect(old.Header.Get("Cache-Control"), "private, no-store", "legacy route cache policy")
	check.Expect(old.JSON(), app.JSON(list), "legacy API document list")
	get("/api/v2/documents", 404)
	get("/docs/ai.json", 404)
	for _, prefix := range []string{"/v1", runner.APIPrefix, "/api"} {
		for _, path := range []string{"ocr", "title", "embeddings", "rerank", "chat/completions"} {
			r := direct(app, routeRequest("POST", base+prefix+"/"+path), 0)
			check.That(r.Status == 404 || r.Status == 405, "unintended route %s/%s", prefix, path)
		}
		get(prefix+"/embeddings/model", 404)
	}
}
