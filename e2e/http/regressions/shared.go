// Package regressions exercises protocol, recovery and storage invariants
// after the shared journeys finish, using a separate disposable library.
package regressions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

type Object = check.Object

const settingsPath = "/settings/models"

// Limit the child lifetime if a regression accepts the invalid configuration.
func rejectedStartup(cmd *exec.Cmd) string {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	check.OK(cmd.Start())
	timer := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	check.That(cmd.Wait() != nil, "expected backend startup to fail")
	return stderr.String()
}

func saveSettings(app *runner.Backend, body Object) Object {
	saved := app.Send("PUT", settingsPath, body, 200)
	check.Expect(saved["overrides"], body, "model overrides")
	check.Expect(saved, app.JSON(settingsPath), "stored settings")
	return saved
}

func rejectSettings(app *runner.Backend, body any) {
	app.Do(app.Request("PUT", settingsPath, body), 400)
}

func legacySettings(app *runner.Backend) {
	settings := app.JSON(settingsPath)
	check.Expect(settings["effective"], Object{}, "legacy effective settings")
	check.Expect(settings["overrides"], Object{}, "legacy settings overrides")
	roles := check.Array(settings["legacy_roles"])
	check.That(len(roles) == 4, "expected four legacy roles")
	for role, value := range (Object{"ocr": "minicpm-ocr", "metadata": "fixture-title", "embedding": Object{"model": "qwen3-embedding-4b"}, "rerank": Object{"model": ""}}) {
		check.That(slices.Contains(roles, any(role)), "missing legacy role %s", role)
		rejectSettings(app, Object{role: value})
	}
	check.Expect(app.JSON(settingsPath), settings, "unchanged legacy settings")
}

// Check sidebar counts against complete member lists. Default browsing sorts
// by upload time, so membership is compared in document ID order.
func members(app *runner.Backend, id int64, expected []int64) {
	rows := api.Settled(app)
	i := slices.IndexFunc(rows, func(row Object) bool { return check.Int(row["id"]) == id })
	check.That(i >= 0, "missing collection %d", id)
	list := app.JSON(fmt.Sprintf("/documents?collection=%d", id))
	var ids []int64
	for _, doc := range check.Rows(list["documents"]) {
		ids = append(ids, check.Int(doc["id"]))
	}
	slices.Sort(ids)
	check.That(slices.Equal(ids, expected) && check.Equal(rows[i]["count"], len(ids)) && check.Equal(list["total"], len(ids)), "collection %d has %v, expected %v", id, ids, expected)
}

// Preserve the existing .snap format and update switch. Object field order
// does not matter. Arrays, missing fields and null values are significant.
func snapshot(module, name string, value any) {
	file := filepath.Join("e2e/http/regressions/snapshots", fmt.Sprintf("e2e__http__regressions__%s__%s.snap", module, name))
	existing, err := os.ReadFile(file)
	update := os.Getenv("INSTA_UPDATE") == "always"
	if err != nil && (!update || !os.IsNotExist(err)) {
		check.OK(err)
	}
	header, body, ok := bytes.Cut(existing, []byte("\n---\n"))
	if ok {
		expected := check.Decode[any](body)
		if check.Equal(expected, value) {
			return
		}
		if !update {
			want, got := pretty(expected), pretty(value)
			a, b := bytes.Split(want, []byte("\n")), bytes.Split(got, []byte("\n"))
			for i := range min(len(a), len(b)) {
				if !bytes.Equal(a[i], b[i]) {
					check.That(false, "%s differs at JSON line %d: got %.512s, expected %.512s", file, i+1, b[i], a[i])
				}
			}
			check.That(false, "%s differs in length", file)
		}
	} else {
		check.That(update && len(existing) == 0, "invalid snapshot %s", file)
		_, source, _, _ := runtime.Caller(1)
		header = []byte(fmt.Sprintf("---\nsource: e2e/http/regressions/%s\nexpression: %s", filepath.Base(source), name))
	}
	data := append(bytes.Clone(header), []byte("\n---\n")...)
	data = append(data, pretty(value)...)
	check.OK(os.WriteFile(file, data, 0644))
	fmt.Println("updated", file)
}

func pretty(value any) []byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	check.OK(encoder.Encode(value))
	return buffer.Bytes()
}
