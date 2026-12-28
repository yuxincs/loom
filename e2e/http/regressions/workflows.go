package regressions

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	var call webhookRequest
	select {
	case call = <-calls:
	case <-time.After(10 * time.Second):
		check.That(false, "missing webhook for document %v", doc["id"])
	}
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

func checkWebhookConfiguration(lib *runner.Library) {
	root := filepath.Join(lib.Root, "invalid-webhooks")
	check.OK(os.MkdirAll(root, 0700))
	for _, raw := range []string{
		`{"archive":{"url":"https://receiver.invalid/private-route","secret":"synthetic-key"}}`,
		`{"archive":{"url":"http://127.0.0.1/private-route#fragment"}}`,
		`{"archive":{"url":"http://127.0.0.1/private-route","secret":""}}`,
		`{"archive":{"url":"http://127.0.0.1/private-route","url":"http://127.0.0.1/other"}}`,
	} {
		cmd := runner.Isolated(runner.Binary(), root)
		cmd.Env = append(cmd.Env, "LOOM_BIND="+runner.Address(), "LOOM_INFERENCE_URL="+lib.Runtime.URL, "LOOM_WEBHOOKS="+raw)
		stderr := rejectedStartup(cmd)
		check.That(strings.Contains(stderr, "LOOM_WEBHOOKS") && !strings.Contains(stderr, "private-route") && !strings.Contains(stderr, "synthetic-key"), "expected a redacted webhook configuration error")
	}
}

func workflows(lib *runner.Library) {
	checkWebhookConfiguration(lib)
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
	root := filepath.Join(lib.Root, "workflows")
	webhookKey := "synthetic-key"
	start := func(destination string) *runner.Backend {
		targets := Object{
			"archive": Object{"url": server.URL + destination, "secret": webhookKey},
			"mirror":  Object{"url": server.URL + "/mirror"},
		}
		return runner.Configured(root, lib.Runtime.URL, map[string]string{"LOOM_WEBHOOKS": string(check.JSON(targets))})
	}
	app := start("/archive")
	defer func() { app.Stop() }()
	empty["webhook_targets"] = []string{"archive", "mirror"}
	check.Expect(app.JSON(path), empty, "only target aliases are public")
	rule := func(name, target string, enabled bool) Object {
		return Object{"name": name, "enabled": enabled, "trigger": "document.uploaded", "action": Object{"type": "webhook", "target": target}}
	}
	active := rule("Archive", "archive", true)
	app.Send("POST", path, rule("Unknown", server.URL, true), 400)
	app.Send("POST", path, rule("  ", "archive", true), 400)
	app.Send("POST", path, rule(strings.Repeat("a", 101), "archive", true), 400)
	invalid := rule("Invalid", "archive", true)
	invalid["url"] = server.URL
	app.Send("POST", path, invalid, 400)
	invalid = rule("Invalid", "archive", true)
	invalid["trigger"] = "document.edited"
	app.Send("POST", path, invalid, 400)
	invalid = rule("Invalid", "archive", true)
	check.Obj(invalid["action"])["url"] = server.URL
	app.Send("POST", path, invalid, 400)
	created := app.Send("POST", path, active, 201)
	id := check.Int(created["id"])
	item := fmt.Sprintf("%s/%d", path, id)
	expected := rule("Archive", "archive", true)
	expected["id"], expected["available"], expected["last_delivered_at"] = id, true, nil
	expected["pending"], expected["failed"] = 0, 0
	check.Expect(created, expected, "new workflow")
	legacy := app.Get(path)
	legacy.URL.Path = "/api/workflows"
	check.Expect(app.Do(legacy, 200).JSON()["workflows"], []Object{created}, "workflow API alias")
	app.Send("POST", path, rule("Another", "archive", true), 409)
	app.Send("POST", path, rule("Archive", "mirror", true), 409)
	current := func() Object {
		rows := check.Rows(app.JSON(path)["workflows"])
		check.That(len(rows) == 1 && check.Int(rows[0]["id"]) == id, "missing persisted workflow")
		return rows[0]
	}
	settled := func(failed int64) {
		runner.Until("webhook acknowledgement", func() bool {
			row := current()
			return check.Int(row["pending"]) == 0 && check.Int(row["failed"]) == failed
		})
		check.Expect(len(calls)+len(mirrors), 0, "unexpected webhook or redirect")
	}

	device := api.Create(root, "Upload client")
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
	app.Stop()
	webhookKey += "-rotated"
	app = start("/archive")
	retry().reply <- 307
	settled(1)
	app.Send("PUT", item, rule("Archive", "archive", false), 200)
	app.Send("POST", item+"/retry", nil, 409)
	march := app.UploadDetail(lib.Doc("march"))
	app.Wait(2, 10)
	settled(1)
	app.Send("PUT", item, active, 200)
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

	// Repointing an alias must not forward an outstanding event to its new
	// owner. The operator explicitly saves the binding for future uploads.
	scan := app.UploadDetail(lib.Doc("january"))
	calls.next("/archive", id, scan, webhookKey)
	app.Stop()
	app = start("/replacement")
	check.Expect(current()["available"], false, "changed webhook address")
	app.Send("POST", item+"/retry", nil, 409)
	check.Expect(app.Send("PUT", item, active, 200)["available"], true, "rebound target")
	settled(0)
	hotel := app.UploadDetail(lib.Doc("hotel"))
	calls.next("/replacement", id, hotel, webhookKey).reply <- 400
	settled(1)
	app.Send("PUT", item, rule("Mirror", "mirror", true), 200)
	settled(0)
	bike := app.UploadDetail(lib.Doc("bicycle"))
	mirrors.next("/mirror", id, bike, "").reply <- 400
	settled(1)
	app.Delete(check.Int(bike["id"]))
	settled(0)

	// Both receivers must get the event before either replies. A slow
	// destination cannot keep a different workflow from completing.
	archive := check.Int(app.Send("POST", path, active, 201)["id"])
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
	app.Send("PUT", item, rule("Mirror", "mirror", false), 200)
	app.Stop()
	app = start("/replacement")
	check.Expect(current()["pending"], 1, "paused delivery survived restart")
	check.Expect(current()["enabled"], false, "pause survived restart")
	app.Send("PUT", item, rule("Mirror", "mirror", true), 200)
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
