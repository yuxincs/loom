package regressions

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Keep the receiver blocked until the test acknowledges the delivery or
// stops the backend. Assertions stay on the serial test goroutine.
type webhookRequest struct {
	req   *http.Request
	body  []byte
	reply chan int
}

type webhookReceiver chan webhookRequest

func (calls webhookReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil {
		return
	}
	call := webhookRequest{r, body, make(chan int, 1)}
	select {
	case calls <- call:
	case <-r.Context().Done():
		return
	}
	select {
	case status := <-call.reply:
		if status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/redirected")
		}
		w.WriteHeader(status)
	case <-r.Context().Done():
	}
}

func (calls webhookReceiver) next(path string, workflowID int64, doc Object, key string) webhookRequest {
	call := check.Receive(calls, 10*time.Second, "missing webhook for document %v", doc["id"])
	r := call.req
	check.That(r.Method == "POST" && r.URL.RequestURI() == path, "unexpected webhook request")
	check.That(r.Header.Get("Authorization") == "" && r.Header.Get("Cookie") == "", "forwarded client credentials")
	check.That(strings.HasPrefix(r.Header.Get("Content-Type"), "application/json"), "expected JSON webhook")
	event := check.Decode[Object](call.body)
	id := check.String(event["id"])
	check.Expect(check.Must(uuid.Parse(id)).String(), id, "delivery UUID")
	check.Must(time.Parse(time.RFC3339, check.String(event["occurred_at"])))
	check.Expect(event, Object{
		"id": id, "type": "document.uploaded", "occurred_at": event["occurred_at"], "workflow_id": workflowID,
		"document": Object{"id": doc["id"], "mime": doc["mime"], "pages": doc["pages"]},
	}, "minimal upload payload")
	check.Expect(r.Header.Get("X-Loom-Event"), event["type"], "webhook event")
	check.Expect(r.Header.Get("X-Loom-Delivery"), id, "webhook delivery")
	check.Expect(r.Header.Get("Idempotency-Key"), id, "delivery retry key")
	stamp := r.Header.Get("X-Loom-Timestamp")
	sent := time.Unix(check.Must(strconv.ParseInt(stamp, 10, 64)), 0)
	check.That(time.Since(sent).Abs() < time.Minute, "unexpected attempt timestamp")
	var signature string
	if key != "" {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(stamp + "."))
		mac.Write(call.body)
		signature = fmt.Sprintf("sha256=%x", mac.Sum(nil))
	}
	check.Expect(r.Header.Get("X-Loom-Signature"), signature, "webhook signature")
	return call
}

func webhookRule(name string, action Object) Object {
	action["type"] = "webhook"
	return Object{"name": name, "enabled": true, "trigger": "document.uploaded", "action": action}
}

func workflows(lib *runner.Library) {
	const path = "/workflows"
	empty := Object{"webhook_targets": []string{}, "workflows": []Object{}}
	check.Expect(lib.Backend.JSON(path), empty, "workflows are opt-in")

	calls := make(webhookReceiver, 8)
	mirrors := make(webhookReceiver, 8)
	mux := http.NewServeMux()
	mux.Handle("/mirror", mirrors)
	mux.Handle("/", calls)
	server := httptest.NewServer(mux)
	defer server.Close()
	webhookKey := "synthetic-key"
	app := lib.Start("workflows")
	defer app.Stop()
	archiveRule := func(route string) Object {
		return webhookRule("Archive", Object{"url": server.URL + route, "secret": webhookKey})
	}
	app.Send("POST", path, webhookRule("Unknown", Object{"target": "archive"}), 400)
	for _, name := range []string{"  ", strings.Repeat("a", 101)} {
		app.Send("POST", path, webhookRule(name, Object{"url": server.URL}), 400)
	}
	invalid := archiveRule("/archive")
	invalid["url"] = server.URL
	app.Send("POST", path, invalid, 400)
	invalid = archiveRule("/archive")
	invalid["trigger"] = "document.edited"
	app.Send("POST", path, invalid, 400)
	created := app.Send("POST", path, archiveRule("/archive"), 201)
	id := check.Int(created["id"])
	item := fmt.Sprintf("%s/%d", path, id)
	ref := check.String(check.Obj(created["action"])["target"])
	expected := webhookRule("Archive", Object{"target": ref})
	expected["id"], expected["available"], expected["last_delivered_at"] = id, true, nil
	expected["pending"], expected["failed"] = 0, 0
	expected["webhook"] = Object{"host": server.Listener.Addr().String(), "signed": true}
	check.Expect(created, expected, "new workflow")
	legacy := app.Get(path)
	legacy.URL.Path = "/api/workflows"
	check.Expect(app.Do(legacy, 200).JSON()["workflows"], []Object{created}, "workflow API alias")
	app.Send("POST", path, archiveRule("/mirror"), 409)
	current := func() Object {
		rows := check.Rows(app.JSON(path)["workflows"])
		check.That(len(rows) == 1 && check.Int(rows[0]["id"]) == id, "missing persisted workflow")
		return rows[0]
	}
	enable := func(enabled bool) {
		row := current()
		input := webhookRule(check.String(row["name"]), check.Obj(row["action"]))
		input["enabled"] = enabled
		app.Send("PUT", item, input, 200)
	}
	settled := func(failed int64) {
		runner.Until("webhook acknowledgement", func() bool {
			row := current()
			return check.Int(row["pending"]) == 0 && check.Int(row["failed"]) == failed
		})
		check.Expect(len(calls)+len(mirrors), 0, "unexpected webhook or redirect")
	}

	device := api.Create(app.Root, "Upload client")
	ledger := lib.Doc("ledger")
	upload := func() *http.Request {
		req := bearer(deviceUpload(app, ledger, "client-key", "Private title"), device)
		req.AddCookie(&http.Cookie{Name: "session", Value: "synthetic"})
		return req
	}
	// A failed enqueue rolls back the upload and its receipt. The original
	// request key must still be usable after the database recovers.
	db := recoveryDB(app)
	defer db.Close()
	check.Must(db.Exec(`CREATE TRIGGER reject_delivery BEFORE INSERT ON workflow_deliveries
		BEGIN SELECT RAISE(ABORT, 'synthetic enqueue failure'); END`))
	app.Do(upload(), 500)
	check.Expect(app.JSON("/documents")["total"], 0, "failed enqueue committed an upload")
	check.Must(db.Exec("DROP TRIGGER reject_delivery"))
	check.OK(db.Close())

	// A successful upload can return while both OCR and notification are
	// blocked. Neither a device replay nor a byte duplicate creates a job.
	lib.Fixtures(Object{ledger.Key(): blockedFixture(ledger)})
	defer lib.Fixtures(nil)
	doc := app.Do(upload(), 201).JSON()
	docID := check.Int(doc["id"])
	hold := lib.Runtime.BlockedOCR(app.PID())
	defer hold.Resume()
	first := calls.next("/archive", id, doc, webhookKey)
	deviceReplay(app.Do(upload(), 200), docID)
	reusedUpload(app.Do(app.UploadRequest(ledger), 200), docID, false)
	check.Expect(current()["pending"], 1, "one pending notification")
	lib.Fixtures(nil)
	hold.Resume()
	app.Wait(1, 10)
	check.OK(first.req.Context().Err())
	first.reply <- 503
	retry := func() webhookRequest {
		call := calls.next("/archive", id, doc, webhookKey)
		check.That(bytes.Equal(call.body, first.body), "delivery payload changed on retry")
		return call
	}
	retry()

	// A new signing key can authenticate the original event after restart.
	// A redirect must stop delivery until the operator explicitly retries.
	webhookKey += "-rotated"
	app.Send("PUT", item, webhookRule("Archive", Object{"target": ref, "secret": webhookKey}), 200)
	app.Restart()
	retry().reply <- 307
	settled(1)
	enable(false)
	app.Send("POST", item+"/retry", nil, 409)
	march := app.UploadDetail(lib.Doc("march"))
	app.Wait(2, 10)
	settled(1)
	enable(true)
	app.Send("POST", item+"/retry", nil, 204)
	retry().reply <- 204
	settled(0)
	check.Must(time.Parse(time.RFC3339, check.String(current()["last_delivered_at"])))
	deviceReplay(app.Do(upload(), 200), docID)

	// Existing documents and locally created revisions are not uploads.
	docPath := fmt.Sprintf("/documents/%d", docID)
	app.Send("POST", docPath+"/reprocess", nil, 202)
	edited := editPages(app, api.WaitForReprocess(app, docID), []int{2, 1}, 200)
	mergeDocuments(app, "copy", nil, 201, edited, march)
	app.Wait(3, 10)
	settled(0)

	// Recreate the previous schema with a real in-flight event and URL
	// fingerprint. The server cannot deliver until a user supplies the URL.
	upgrade := func() {
		app.Stop()
		old := recoveryDB(app)
		defer old.Close()
		check.Must(old.Exec("DROP TABLE workflow_webhooks"))
		check.Must(old.Exec("UPDATE workflows SET target='archive' WHERE id=?", id))
		check.OK(old.Close())
		app.Restart()
		row := current()
		absent(row, "webhook")
		check.Expect(row["available"], false, "unconfigured legacy workflow")
		check.Expect(row["pending"], 1, "held legacy delivery")
		app.Send("POST", item+"/retry", nil, 409)
		app.Send("PUT", item, webhookRule("Archive", Object{"target": "archive"}), 400)
	}
	scan := app.UploadDetail(lib.Doc("january"))
	original := calls.next("/archive", id, scan, webhookKey)
	upgrade()
	check.Expect(app.Send("PUT", item, archiveRule("/archive"), 200)["available"], true, "restored receiver")
	replayed := calls.next("/archive", id, scan, webhookKey)
	check.That(bytes.Equal(replayed.body, original.body), "upgrade changed the pending event")
	// A different receiver must never inherit the old event.
	upgrade()
	app.Send("PUT", item, archiveRule("/replacement"), 200)
	settled(0)
	hotel := app.UploadDetail(lib.Doc("hotel"))
	calls.next("/replacement", id, hotel, webhookKey).reply <- 400
	settled(1)
	app.Send("PUT", item, webhookRule("Mirror", Object{"url": server.URL + "/mirror"}), 200)
	settled(0)
	bike := app.UploadDetail(lib.Doc("bicycle"))
	mirrors.next("/mirror", id, bike, "").reply <- 400
	settled(1)
	app.Delete(check.Int(bike["id"]))
	settled(0)

	// Both receivers must get the event before either replies. A slow
	// destination cannot keep a different workflow from completing.
	archive := check.Int(app.Send("POST", path, archiveRule("/replacement"), 201)["id"])
	bike = app.UploadDetail(lib.Doc("bicycle"))
	slow := mirrors.next("/mirror", id, bike, "")
	fast := calls.next("/replacement", archive, bike, webhookKey)
	check.That(fast.req.Header.Get("X-Loom-Delivery") != slow.req.Header.Get("X-Loom-Delivery"), "reused delivery ID")
	fast.reply <- 204
	runner.Until("independent delivery", func() bool {
		for _, w := range check.Rows(app.JSON(path)["workflows"]) {
			if check.Int(w["id"]) == archive {
				return w["last_delivered_at"] != nil
			}
		}
		return false
	})
	check.OK(slow.req.Context().Err())
	app.Send("DELETE", fmt.Sprintf("%s/%d", path, archive), nil, 204)

	// Pause while the request is outstanding. A restart keeps the queue,
	// and re-enabling it resumes with the same event and no new upload.
	enable(false)
	app.Restart()
	check.Expect(current()["pending"], 1, "paused delivery survived restart")
	check.Expect(current()["enabled"], false, "pause survived restart")
	enable(true)
	resumed := mirrors.next("/mirror", id, bike, "")
	check.That(bytes.Equal(slow.body, resumed.body), "paused delivery changed")
	resumed.reply <- 204
	settled(0)
	app.Send("DELETE", item, nil, 204)
	check.Expect(app.JSON(path), empty, "deleted workflow")
	app.Send("POST", item+"/retry", nil, 404)
	log := app.Log()
	check.That(!strings.Contains(log, server.URL) && !strings.Contains(log, "synthetic-key"), "webhook configuration leaked into logs")
}
