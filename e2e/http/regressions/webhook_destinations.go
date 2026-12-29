package regressions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Set up a webhook entirely through the API, with no deployment configuration.
func webhookDestinations(lib *runner.Library) {
	const path, route, key = "/workflows", "/private-route?ref=private-query", "synthetic-key"
	calls := make(webhookReceiver, 8)
	server := httptest.NewServer(calls)
	defer server.Close()
	app := lib.Start("webhook-destinations")
	defer app.Stop()
	device := api.Create(app.Root, "Workflow reader")
	redacted := func(data []byte) {
		for _, value := range []string{"private-route", "private-query", key} {
			check.That(!bytes.Contains(data, []byte(value)), "exposed private webhook configuration")
		}
	}
	url := server.URL + route
	input := webhookRule("Archive", Object{"url": url, "secret": key})
	redacted(app.Do(bearer(app.Request("POST", path, input), device), 403).Body)
	for _, bad := range []Object{
		{"url": "https://receiver.invalid" + route}, {"url": url + "#fragment"},
		{"url": url, "target": "archive"}, {"url": url, "secret": nil},
		{"url": url, "secret": " "}, {"secret": key},
	} {
		redacted(app.Do(app.Request("POST", path, webhookRule("Invalid", bad)), 400).Body)
	}
	duplicate := json.RawMessage(fmt.Sprintf(
		`{"name":"Invalid","enabled":true,"trigger":"document.uploaded","action":{"type":"webhook","url":%q,"url":%q}}`, url, server.URL))
	redacted(app.Do(app.Request("POST", path, duplicate), 400).Body)
	legacy := app.Request("POST", path, input)
	legacy.URL.Path = "/api/workflows"
	created := app.Do(legacy, 201).JSON()
	redacted(check.JSON(created))
	id := check.Int(created["id"])
	item := fmt.Sprintf("%s/%d", path, id)
	target := check.String(check.Obj(created["action"])["target"])
	check.That(target != "" && target != url, "expected a private target reference")
	check.Expect(created["action"], Object{"type": "webhook", "target": target}, "redacted webhook action")
	check.Expect(created["webhook"], Object{"host": server.Listener.Addr().String(), "signed": true}, "receiver summary")
	check.Expect(app.JSON(path), Object{"webhook_targets": []string{}, "workflows": []Object{created}}, "workflow-scoped destination")
	app.Send("POST", path, webhookRule("Another", Object{"url": url}), 409)
	app.Send("POST", path, webhookRule("Another", Object{"target": target}), 400)
	rotate := webhookRule("Archive", Object{"target": target, "secret": key + "-rotated"})
	redacted(app.Do(bearer(app.Request("PUT", item, rotate), device), 403).Body)

	current := func() Object {
		rows := check.Rows(app.JSON(path)["workflows"])
		check.That(len(rows) == 1 && check.Int(rows[0]["id"]) == id, "missing managed workflow")
		return rows[0]
	}
	settled := func(failed int) {
		runner.Until("webhook result", func() bool { return check.Int(current()["pending"]) == 0 })
		check.Expect(current()["failed"], failed, "failed webhook count")
	}
	stored := func(count int) {
		db := app.DB()
		defer db.Close()
		check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM workflow_webhooks WHERE workflow_id=?", id), count, "private webhook records")
	}
	stored(1)
	doc := app.UploadDetail(lib.Doc("ledger"))
	first := calls.next(route, id, doc, key)
	first.reply <- 400
	settled(1)
	app.Wait(1, 10)
	app.Stop()

	// Check both SQLite and its journal after the process has stopped. A
	// missing key must not silently replace the key protecting queued work.
	for _, file := range check.Must(os.ReadDir(app.Root)) {
		if file.Type().IsRegular() {
			redacted(check.Must(os.ReadFile(filepath.Join(app.Root, file.Name()))))
		}
	}
	keyFile := filepath.Join(app.Root, "webhook.key")
	info := check.Must(os.Lstat(keyFile))
	check.That(info.Mode().IsRegular() && info.Mode().Perm() == 0600, "expected owner-only webhook key")
	check.OK(os.Rename(keyFile, keyFile+".backup"))
	app.Restart()
	check.Expect(current()["available"], false, "missing webhook key")
	app.Send("POST", item+"/retry", nil, 409)
	redacted(app.Do(app.Request("PUT", item, input), 503).Body)
	check.Expect(current()["failed"], 1, "unavailable key retained old deliveries")
	app.Stop()
	_, err := os.Lstat(keyFile)
	check.That(os.IsNotExist(err), "unexpected replacement webhook key")
	check.OK(os.Rename(keyFile+".backup", keyFile))
	app.Restart()
	check.Expect(current()["available"], true, "restored webhook key")

	// Preserve the event across a restart, an ordinary edit and a key rotation.
	update := func(action Object) Object { return app.Send("PUT", item, webhookRule("Archive", action), 200) }
	retry := func(secret string, status int) {
		app.Send("POST", item+"/retry", nil, 204)
		call := calls.next(route, id, doc, secret)
		check.That(bytes.Equal(call.body, first.body), "changed webhook event after editing its destination")
		call.reply <- status
	}
	check.Expect(update(Object{"target": target})["failed"], 1, "edit retained failed event")
	retry(key, 400)
	settled(1)
	redacted(check.JSON(app.Send("PUT", item, rotate, 200)))
	retry(key+"-rotated", 204)
	settled(0)
	check.That(current()["last_delivered_at"] != nil, "missing signed delivery time")
	unsigned := update(Object{"target": target, "secret": ""})
	check.Expect(check.Obj(unsigned["webhook"])["signed"], false, "explicit removal of signing key")
	calls.next(route, id, app.UploadDetail(lib.Doc("march")), "").reply <- 400
	settled(1)
	check.Expect(app.Send("PUT", item, input, 200)["failed"], 1, "same URL retained failed event")
	replaced := update(Object{"url": server.URL + "/replacement"})
	check.Expect(replaced["failed"], 0, "replacement retired old delivery")
	check.Expect(replaced["last_delivered_at"], nil, "replacement cleared old delivery time")
	calls.next("/replacement", id, app.UploadDetail(lib.Doc("hotel")), "").reply <- 204
	settled(0)

	// A stale editor cannot change signing on a newly configured receiver.
	app.Send("PUT", item, rotate, 400)
	app.Restart()
	calls.next("/replacement", id, app.UploadDetail(lib.Doc("bicycle")), "").reply <- 204
	settled(0)
	stored(1)
	app.Send("DELETE", item, nil, 204)
	stored(0)
	app.Wait(4, 10)
	check.Expect(len(calls), 0, "unexpected delivery after destination change")
	redacted([]byte(app.Log()))
}
