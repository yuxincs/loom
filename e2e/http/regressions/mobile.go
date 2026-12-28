package regressions

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yuxincs/loom/e2e/fixtures"
	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

const deviceUploadKey = "file_07.1-~"

func bearer(req *http.Request, d api.Device) *http.Request {
	req.Header.Set("Authorization", "Bearer "+d.Token)
	return req
}

func denied(client *runner.Backend, req *http.Request) {
	res := client.Do(req, 401)
	check.That(strings.HasPrefix(res.Header.Get("WWW-Authenticate"), "Bearer"), "missing Bearer challenge")
}

func deviceUpload(client *runner.Backend, doc fixtures.Document, key, title string) *http.Request {
	doc.Title = title
	req := client.UploadRequest(doc)
	req.Header.Set("Idempotency-Key", key)
	return req
}

func deviceReplay(res runner.Response, id int64) Object {
	check.That(res.Status == 200 && res.Header.Get("Idempotency-Replayed") == "true", "missing replay acknowledgement")
	doc := res.JSON()
	check.Expect(doc["id"], id, "replayed upload ID")
	return doc
}

// Retry keys are scoped per device. All submissions still share one original.
func deviceProcessing(app *runner.Backend, receipts int) {
	app.Wait(1, 30)
	rows := check.Rows(app.JSON("/metrics")["metrics"])
	i := slices.IndexFunc(rows, func(row Object) bool { return row["name"] == "ocr" })
	check.That(i >= 0 && check.Int(rows[i]["count"]) == 1, "repeated device OCR")
	check.Expect(len(check.Must(os.ReadDir(filepath.Join(app.Root, "originals")))), 1, "device originals")
	db := app.DB()
	defer db.Close()
	check.Expect(runner.Scalar[int](db, `SELECT count(*) FROM upload_receipts
		WHERE typeof(key_hash)='blob' AND length(key_hash)=32
		AND typeof(payload_hash)='blob' AND length(payload_hash)=32`), receipts, "hashed receipts")
	check.Expect(runner.Scalar[int](db, "SELECT (SELECT count(*) FROM pending_uploads)+(SELECT count(*) FROM ingest_jobs)"), 0, "pending device uploads")
	app.Audit()
}

func provisionDevices(app *runner.Backend) (api.Device, api.Device) {
	phone := api.Create(app.Root, "Field phone")
	tablet := api.Create(app.Root, "Office tablet")
	check.That(phone.ID != tablet.ID && phone.Token != tablet.Token, "device credentials must be unique")
	list := check.Decode[[]Object](api.DeviceCommand(app.Root, "list"))
	check.Expect(len(list), 2, "device listing")
	for _, d := range []api.Device{phone, tablet} {
		i := slices.IndexFunc(list, func(row Object) bool { return check.Int(row["id"]) == d.ID })
		check.That(i >= 0 && list[i]["name"] == d.Name, "unexpected device listing")
		absent(list[i], "token", "token_hash")
		check.That(!bytes.Contains(check.JSON(list[i]), []byte(d.Token)), "device token in listing")
	}
	db := app.DB()
	defer db.Close()
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM device_tokens WHERE typeof(token_hash)='blob' AND length(token_hash)=32"), 2, "device token hashes")
	return phone, tablet
}

func checkDeviceSecrets(root string, devices ...api.Device) {
	for _, entry := range check.Must(os.ReadDir(root)) {
		if !entry.Type().IsRegular() {
			continue
		}
		data := check.Must(os.ReadFile(filepath.Join(root, entry.Name())))
		for _, device := range devices {
			check.That(!bytes.Contains(data, []byte(device.Token)), "device token persisted on disk")
		}
	}
}

func firstDeviceUpload(app, tls *runner.Backend, phone api.Device, scan fixtures.Document) Object {
	req := tls.Get("/documents")
	req.Host = "localhost"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	denied(tls, req)
	invalid := api.Device{Token: "invalid"}
	denied(tls, bearer(tls.Get("/documents"), invalid))
	req = bearer(tls.Get("/documents"), phone)
	req.Header.Add("Authorization", "Bearer other")
	denied(tls, req)
	denied(tls, tls.Request("POST", "/documents", nil))
	denied(app, bearer(app.Get("/documents"), invalid))
	req = app.Get("/documents")
	req.Host = "foreign.invalid"
	app.Do(req, 403)
	request := func(key string) *http.Request { return bearer(deviceUpload(tls, scan, key, "April"), phone) }
	for _, key := range []string{"", "space here", strings.Repeat("a", 129)} {
		tls.Do(request(key), 400)
	}
	req = request(deviceUploadKey)
	req.Header.Add("Idempotency-Key", "second")
	tls.Do(req, 400)
	// Failed PDF validation must release the provisional file and the key.
	truncated := scan
	truncated.Bytes = scan.Bytes[:5]
	tls.Do(bearer(deviceUpload(tls, truncated, deviceUploadKey, "April"), phone), 400)

	// An app upgrade can change paths between a submission and retry.
	// Race both versions of the same upload against a shared receipt.
	legacy := &runner.Backend{URL: strings.TrimSuffix(tls.URL, "/v1"), HTTP: tls.HTTP}
	old := bearer(deviceUpload(legacy, scan, deviceUploadKey, "April"), phone)
	var a, b runner.Response
	var failure error
	var wg sync.WaitGroup
	wg.Go(func() { failure = check.Catch(func() { a = tls.Do(old, 0) }) })
	b = tls.Do(request(deviceUploadKey), 0)
	wg.Wait()
	check.OK(failure)
	if a.Status != 201 {
		a, b = b, a
	}
	check.That(a.Status == 201 && len(a.Header.Values("Idempotency-Replayed")) == 0, "expected one creation")
	created := a.JSON()
	absent(created, "upload_duplicate")
	id := check.Int(created["id"])
	absent(deviceReplay(b, id), "upload_duplicate")
	deviceProcessing(app, 1)
	changed := scan
	changed.Bytes = append(bytes.Clone(scan.Bytes), '\n')
	for _, conflict := range []*http.Request{deviceUpload(tls, scan, deviceUploadKey, "May"), deviceUpload(tls, changed, deviceUploadKey, "April")} {
		tls.Do(bearer(conflict, phone), 409)
	}
	path := fmt.Sprintf("/documents/%d", id)
	detail := app.JSON(path)
	for _, resource := range []string{path + "/file", path + "/thumbnail?width=96", firstFigurePath(detail)} {
		denied(tls, tls.Get(resource))
		data := tls.Do(bearer(tls.Get(resource), phone), 200).Body
		check.That(len(data) > 0, "empty device response for %s", resource)
		if resource != path+"/file" {
			continue
		}
		check.That(bytes.Equal(data, scan.Bytes), "device download changed original")
		for _, client := range []*runner.Backend{tls, legacy} {
			part := func() *http.Request {
				req := client.Get(resource)
				req.Header.Set("Range", "bytes=0-4")
				return req
			}
			denied(client, part())
			res := client.Do(bearer(part(), phone), 206)
			check.That(bytes.Equal(res.Body, scan.Bytes[:5]), "wrong device range bytes")
		}
	}
	denied(tls, tls.Request("DELETE", path, nil))
	return detail
}

// Incomplete TLS settings must fail before binding a listener. Limit the
// child lifetime even if a regression incorrectly starts the service.
func checkDeviceConfiguration(root, inference string) {
	cert := filepath.Join(root, "cert.pem")
	for _, setting := range []string{"LOOM_HTTPS_BIND", "LOOM_TLS_CERT", "LOOM_TLS_KEY", "invalid-pem"} {
		cmd := runner.Isolated(runner.Binary(), root)
		cmd.Env = append(cmd.Env, "LOOM_BIND="+runner.Address(), "LOOM_INFERENCE_URL="+inference)
		expected := "LOOM_HTTPS_BIND, LOOM_TLS_CERT and LOOM_TLS_KEY"
		switch setting {
		case "invalid-pem":
			cmd.Env = append(cmd.Env, "LOOM_HTTPS_BIND="+runner.Address(), "LOOM_TLS_CERT="+cert, "LOOM_TLS_KEY="+cert)
			expected = "TLS certificate chain"
		case "LOOM_HTTPS_BIND":
			cmd.Env = append(cmd.Env, setting+"="+runner.Address())
		default:
			cmd.Env = append(cmd.Env, setting+"="+cert)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		check.OK(cmd.Start())
		timer := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
		err := cmd.Wait()
		timer.Stop()
		check.That(err != nil && strings.Contains(stderr.String(), expected), "backend failed to reject %s: %s", setting, stderr.String())
	}
}

func checkDeviceListeners(app, tls *runner.Backend, phone api.Device) {
	for _, item := range []struct{ dir, path string }{{"frontend/dist", "/"}, {"api/dist", "/docs/"}} {
		dir := filepath.Join(app.Root, item.dir)
		check.OK(os.MkdirAll(dir, 0700))
		check.OK(os.WriteFile(filepath.Join(dir, "index.html"), []byte("static fixture"), 0600))
		static := func(client *runner.Backend) *http.Request {
			url := strings.TrimSuffix(client.URL, runner.APIPrefix) + item.path
			return check.Must(http.NewRequest("GET", url, nil))
		}
		check.Expect(string(app.Do(static(app), 200).Body), "static fixture", "local frontend asset")
		tls.Do(bearer(static(tls), phone), 404)
	}
	denied(tls, tls.Request("PUT", settingsPath, Object{}))
	query := Object{"q": "April"}
	denied(tls, tls.SearchRequest(query))
	denied(app, bearer(app.SearchRequest(query), api.Device{Token: "invalid"}))
	for _, path := range []string{"/collections", "/metrics", "/documents", settingsPath} {
		denied(tls, tls.Get(path))
		res := tls.Do(bearer(tls.Get(path), phone), 200)
		check.Expect(res.Header.Get("Cache-Control"), "private, no-store", "device cache policy")
	}
	for _, req := range []*http.Request{tls.Get("/documents"), tls.SearchRequest(query)} {
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		tls.Do(bearer(req, phone), 403)
	}
	req := app.Get("/documents")
	req.Host = "[::1].invalid"
	app.Do(req, 403)
}

// A WAL writer does not block readers. Use an exclusive file lock so local
// retrieval and device authentication both exercise their request deadlines.
func blockedDeviceSearch(app, tls *runner.Backend, phone api.Device) {
	lock := recoveryDB(app)
	defer lock.Close()
	check.Must(lock.Exec("PRAGMA locking_mode=EXCLUSIVE; BEGIN EXCLUSIVE;"))
	query := Object{"q": "April"}
	for _, client := range []*runner.Backend{app, tls} {
		req := client.SearchRequest(query)
		if client == tls {
			bearer(req, phone)
		}
		ctx, cancel := context.WithTimeout(req.Context(), 800*time.Millisecond)
		res := client.Do(req.WithContext(ctx), 503)
		cancel()
		check.Expect(res.JSON()["detail"], "Search timed out. Please retry.", "locked search response")
	}
	check.OK(lock.Close())
	res := tls.Do(bearer(tls.SearchRequest(query), phone), 200)
	check.Expect(res.Header.Get("Cache-Control"), "private, no-store", "recovered search cache policy")
	hits := res.JSON()
	check.That(check.Int(hits["total"]) == 1 && check.Rows(hits["documents"])[0]["title"] == "April", "device search after lock release")
}

func mobile(lib *runner.Library) {
	root := filepath.Join(lib.Root, "devices")
	client := api.HTTPS(root)
	defer client.CloseIdleConnections()
	checkDeviceConfiguration(root, lib.Runtime.URL)
	start := func() (*runner.Backend, *runner.Backend) {
		server, url := runner.StartWithTLS(root, lib.Runtime.URL)
		return server, &runner.Backend{URL: url, HTTP: client}
	}
	app, tls := start()
	defer app.Stop()
	scan := lib.Doc("march")
	phone, tablet := provisionDevices(app)
	checkDeviceListeners(app, tls, phone)
	detail := firstDeviceUpload(app, tls, phone, scan)
	blockedDeviceSearch(app, tls, phone)
	id := check.Int(detail["id"])
	app.Stop()

	// Recreate the old one-receipt-per-document schema. Its original key
	// must survive alongside a new key from a second device after migration.
	db := recoveryDB(app)
	check.Must(db.Exec(`ALTER TABLE upload_receipts RENAME TO current_receipts;
		CREATE TABLE upload_receipts (
			device_id INTEGER NOT NULL, key_hash BLOB NOT NULL CHECK(length(key_hash)=32),
			payload_hash BLOB NOT NULL CHECK(length(payload_hash)=32),
			document_id INTEGER UNIQUE REFERENCES documents(id) ON DELETE SET NULL,
			PRIMARY KEY(device_id,key_hash)
		) WITHOUT ROWID;
		INSERT INTO upload_receipts SELECT device_id,key_hash,payload_hash,document_id FROM current_receipts;
		DROP TABLE current_receipts;
		DELETE FROM document_fingerprints;`))
	// Exercise an interrupted write and stale or unsafe ownership markers.
	const name = "11111111-1111-4111-8111-111111111111.pdf"
	originals := filepath.Join(root, "originals")
	original := check.Must(os.ReadDir(originals))[0].Name()
	orphan := filepath.Join(originals, name)
	check.Must(db.Exec("INSERT INTO pending_uploads(name) VALUES(?)", name))
	check.OK(os.WriteFile(orphan, []byte("partial"), 0600))
	marker := filepath.Join(root, "keep.pdf")
	check.OK(os.WriteFile(marker, []byte("keep"), 0600))
	check.Must(db.Exec(`INSERT INTO pending_uploads(name) VALUES(?),('../keep.pdf'),('22222222-2222-4222-8222-222222222222.jpg')`, original))
	check.OK(db.Close())

	app, tls = start()
	defer app.Stop()
	requireAbsent(orphan)
	check.Expect(string(check.Must(os.ReadFile(marker))), "keep", "file outside original directory")
	check.That(bytes.Equal(check.Must(os.ReadFile(filepath.Join(originals, original))), scan.Bytes), "committed original removed")
	renamed := scan
	renamed.Name = "retransmitted.pdf"
	retry := func(device api.Device) *http.Request {
		return bearer(deviceUpload(tls, renamed, deviceUploadKey, " April "), device)
	}
	latest := deviceReplay(tls.Do(retry(phone), 200), id)
	check.Expect(latest, detail, "retransmitted upload")
	check.Expect(latest["status"], "ready", "retransmitted readiness")
	deviceProcessing(app, 1)
	for _, replay := range []bool{false, true} {
		remote := bearer(deviceUpload(tls, scan, deviceUploadKey, "Tablet"), tablet)
		local := deviceUpload(app, scan, deviceUploadKey, "Local")
		for _, res := range []runner.Response{tls.Do(remote, 200), app.Do(local, 200)} {
			doc := reusedUpload(res, id, replay)
			check.Expect(doc["title"], "April", "duplicate upload changed title")
		}
	}
	tls.Do(retry(tablet), 409)
	check.Expect(deviceReplay(tls.Do(retry(phone), 200), id), detail, "phone receipt after tablet conflict")
	deviceProcessing(app, 3)
	path := fmt.Sprintf("/documents/%d", id)
	api.DeviceCommand(root, "revoke", strconv.FormatInt(tablet.ID, 10))
	denied(tls, bearer(tls.Get(path), tablet))
	tls.Do(bearer(tls.Request("DELETE", path, nil), phone), 204)
	tls.Do(retry(phone), 410)
	app.Do(deviceUpload(app, scan, deviceUploadKey, "Local"), 410)
	check.Expect(app.JSON("/documents")["total"], 0, "deleted upload")
	runner.Until("last shared upload's image cleanup", func() bool { return check.Catch(app.Audit) == nil })
	app.Stop()
	app, tls = start()
	defer app.Stop()
	denied(tls, bearer(tls.Get("/documents"), tablet))
	tls.Do(bearer(deviceUpload(tls, scan, deviceUploadKey, "April"), phone), 410)
	app.Do(deviceUpload(app, scan, deviceUploadKey, "Local"), 410)
	check.Expect(app.JSON("/documents")["total"], 0, "deleted receipts after restart")
	app.Stop()
	checkDeviceSecrets(root, phone, tablet)
}
