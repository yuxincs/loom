package api

import (
	"fmt"
	"strings"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Save creates a collection when id is zero and edits it otherwise.
func Save(app *runner.Backend, id int64, name, description string) int64 {
	method, path, status := "POST", "/collections", 201
	if id != 0 {
		method, path, status = "PUT", fmt.Sprintf("/collections/%d", id), 200
	}
	saved := app.Send(method, path, Object{"name": name, "description": description}, status)
	key := check.Int(saved["id"])
	check.That(key > 0 && (id == 0 || id == key) && saved["name"] == strings.TrimSpace(name), "unexpected saved collection %s", check.JSON(saved))
	return key
}

func SetMember(app *runner.Backend, id, doc int64, include bool) {
	method := "DELETE"
	if include {
		method = "PUT"
	}
	app.Send(method, fmt.Sprintf("/collections/%d/documents/%d", id, doc), nil, 204)
}

func Settled(app *runner.Backend) []Object {
	var rows []Object
	runner.Until("collection matching", func() bool {
		rows = check.Rows(app.JSON("/collections")["collections"])
		for _, row := range rows {
			if check.Int(row["pending"]) != 0 {
				return false
			}
		}
		return true
	})
	return rows
}

func collection(app *runner.Backend, name string) Object {
	for _, row := range Settled(app) {
		if row["name"] == strings.TrimSpace(name) {
			return row
		}
	}
	check.That(false, "missing collection %s", name)
	return nil
}
