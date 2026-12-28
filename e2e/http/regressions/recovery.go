package regressions

import (
	"bytes"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
	"golang.org/x/sys/unix"
)

func recovery(lib *runner.Library) {
	sharedImageDeletion(lib)
	interruptedImageWrite(lib)
	interruptedUpload(lib)
	retryCheckpoints(lib)
	uploadDuringBackoff(lib)
	deleteDuringOCR(lib)
	refreshChanges(lib)
	resumePDF(lib)
	publishDuringRefresh(lib)
	supervisedRefresh(lib)
	manyFigures(lib)
}

// Only the isolated recovery libraries may inject failures into SQLite.
func recoveryDB(app *runner.Backend) *sql.DB {
	file := url.URL{Scheme: "file", Path: filepath.Join(app.Root, "loom.sqlite"), RawQuery: "mode=rw&_pragma=busy_timeout(5000)"}
	return check.Must(sql.Open("sqlite", file.String()))
}

func recoveryCount(db *sql.DB, table string) int {
	return runner.Scalar[int](db, "SELECT count(*) FROM "+table)
}

func fixturePNG(d fixtures.Document) []byte {
	flags := check.Decode[[]struct {
		PNG []byte `json:"png"`
	}](check.JSON(d.Record["figures"]))
	check.That(len(flags) > 0, "missing fixture PNG")
	return flags[0].PNG
}

func firstFigurePath(doc Object) string {
	images := check.Rows(doc["images"])
	check.That(len(images) > 0, "document %v missing images", doc["id"])
	return fmt.Sprintf("/documents/%d/images/%d", check.Int(doc["id"]), check.Int(images[0]["id"]))
}

func blockedFixture(doc fixtures.Document) Object {
	record := maps.Clone(doc.Record)
	record["block"] = true
	return record
}

func lockFixture(file *os.File) func() {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		check.OK(err)
	}
	return func() { _ = file.Close() }
}

func waitReleaseClosed(r *fixtures.Release, limit time.Duration) {
	select {
	case <-r.Done:
	case <-time.After(limit):
		check.That(false, "provider did not observe cancelled inference")
	}
}

func waitCancelled(lib *runner.Library, r *fixtures.Release) {
	waitReleaseClosed(r, 2*time.Second)
	runner.UntilWithin("removing cancelled crops", 2*time.Second, func() bool { return noScratchImages(lib) })
}

func noScratchImages(lib *runner.Library) bool {
	for _, e := range check.Must(os.ReadDir(lib.Root)) {
		if strings.HasPrefix(e.Name(), ".loom-ocr-") || strings.HasPrefix(e.Name(), "loom-ocr-") {
			return false
		}
	}
	return true
}

func sharedImageDeletion(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "deletion"), lib.Runtime.URL)
	defer app.Stop()
	a, b := app.Upload(lib.Doc("january")), app.Upload(lib.Doc("march"))
	app.Wait(2, 30)
	app.Audit()
	route := firstFigurePath(app.JSON(fmt.Sprintf("/documents/%d", b)))
	png := app.Do(app.Get(route), 200).Body
	db := app.DB()
	defer db.Close()
	original := runner.Scalar[string](db, "SELECT path FROM documents WHERE id=?", b)
	held := filepath.Join(app.Root, "held.pdf")
	check.OK(os.Rename(original, held))
	app.Delete(a)
	check.That(bytes.Equal(app.Do(app.Get(route), 200).Body, png), "shared image depended on its original")
	app.Audit()
	check.OK(os.Rename(held, original))
	// Hold the last copy across deletion. Dropping the lock alone must
	// unblock cleanup without another HTTP request or background scan.
	hash := fixtures.Hash(png)
	release := lockFixture(check.Must(os.Open(filepath.Join(app.Root, "images", hash[:1]))))
	defer release()
	app.Delete(b)
	check.Expect(recoveryCount(db, "pending_image_tasks"), 1, "pending final image deletion")
	release()
	runner.UntilWithin("last image removal", 3*time.Second, func() bool { return check.Catch(app.Audit) == nil })
	app.Do(app.Get(route), 404)
	check.Expect(app.JSON("/documents")["total_chunks"], 0, "chunks after deletion")
	fmt.Println("ok   deleting a shared image only after its final reference")
}

func interruptedImageWrite(lib *runner.Library) {
	root := filepath.Join(lib.Root, "restart")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	db := recoveryDB(app)
	defer db.Close()
	// Abort the real checkpoint after the file has been synced. Nothing
	// should become visible, and the task must survive rollback.
	check.Must(db.Exec(`CREATE TRIGGER interrupted BEFORE INSERT ON document_images
        BEGIN SELECT RAISE(ABORT,'interrupted publication'); END;`))
	doc := lib.Doc("bicycle")
	id := app.Upload(doc)
	data := fixturePNG(doc)
	hash := fixtures.Hash(data)
	dir := filepath.Join(root, "images", hash[:1])
	file := filepath.Join(dir, hash+".png")
	runner.Until("durable task before publication", func() bool {
		_, err := os.Stat(file)
		return err == nil && recoveryCount(db, "pending_image_tasks") == 1
	})
	app.Stop()
	check.That(recoveryCount(db, "document_images") == 0 && recoveryCount(db, "ingest_jobs") == 1, "incomplete OCR became visible")
	check.Must(db.Exec("DROP TRIGGER interrupted"))
	check.OK(os.Truncate(file, 19))
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(1, 30)
	app.Audit()
	check.That(bytes.Equal(check.Must(os.ReadFile(file)), data), "torn image was not repaired")
	check.Expect(app.JSON(fmt.Sprintf("/documents/%d", id))["content"], doc.Record["markdown"], "recovered OCR")

	release := lockFixture(check.Must(os.Open(dir)))
	defer release()
	app.Delete(id)
	check.Must(os.Stat(file))
	check.That(recoveryCount(db, "pending_image_tasks") == 1 && recoveryCount(db, "document_images") == 0 &&
		recoveryCount(db, "document_chunks") == 0, "deletion did not atomically retire references")
	app.Stop()
	release()

	// Abort acknowledgement to model a crash after successful unlink.
	check.Must(db.Exec(`CREATE TRIGGER interrupted BEFORE DELETE ON pending_image_tasks
        BEGIN SELECT RAISE(ABORT,'interrupted acknowledgement'); END;`))
	const offline = "http://127.0.0.1:0/v1"
	app = runner.Start(root, offline)
	defer app.Stop()
	runner.Until("unlinked image", func() bool { _, err := os.Stat(file); return os.IsNotExist(err) })
	app.Stop()
	check.Expect(recoveryCount(db, "pending_image_tasks"), 1, "pending unlink acknowledgement")
	check.Must(db.Exec("DROP TRIGGER interrupted"))
	app = runner.Start(root, offline)
	defer app.Stop()
	runner.Until("idempotent cleanup without inference", func() bool { return recoveryCount(db, "pending_image_tasks") == 0 })
	app.Audit()
	fmt.Println("ok   torn write, rollback, deletion, lost acknowledgement and offline recovery")
}

func interruptedUpload(lib *runner.Library) {
	root := filepath.Join(lib.Root, "disconnect")
	doc := lib.Doc("march")
	lib.Fixtures(Object{doc.Key(): blockedFixture(doc)})
	defer lib.Fixtures(nil)
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	id := app.Upload(doc)
	paused := lib.Runtime.BlockedOCR(app.PID())
	check.That(noScratchImages(lib), "named crop left during OCR")
	app.Stop()
	waitCancelled(lib, paused)
	lib.Fixtures(nil)
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(1, 30)
	check.Expect(app.JSON(fmt.Sprintf("/documents/%d", id))["title"], doc.Title, "preserved upload title")
	app.Audit()
	fmt.Println("ok   OCR cancellation, persisted upload, user title and restart")
}

// Verify the normal two-second backoff inside the statement that sets it,
// then persist a shorter test deadline before the backend arms its timer.
func firstRetryAfter(db *sql.DB, delay time.Duration) {
	check.Must(db.Exec(fmt.Sprintf(`CREATE TRIGGER first_retry AFTER UPDATE OF attempts ON ingest_jobs
        WHEN NEW.attempts=1 BEGIN
            SELECT RAISE(ABORT, 'unexpected initial backoff') WHERE NEW.retry_at != unixepoch()+2;
            UPDATE ingest_jobs SET retry_at=unixepoch('subsec')+%d/1000.0 WHERE document_id=NEW.document_id;
        END;`, delay.Milliseconds())))
}

func retryCheckpoints(lib *runner.Library) {
	root := filepath.Join(lib.Root, "checkpoints")
	doc := lib.Doc("january")
	app := runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	db := recoveryDB(app)
	defer db.Close()
	firstRetryAfter(db, 200*time.Millisecond)
	retrying := func(stage string) bool {
		return runner.Scalar[bool](db, `SELECT EXISTS(SELECT 1 FROM ingest_jobs
            WHERE stage=? AND attempts>0 AND retry_at>0)`, stage)
	}
	// A malformed crop must fail the entire checkpoint.
	broken := check.Decode[Object](check.JSON(doc.Record))
	check.Rows(broken["figures"])[0]["png"] = []int{0, 1, 2}
	lib.Fixtures(Object{doc.Key(): broken})
	defer lib.Fixtures(nil)
	id := app.Upload(doc)
	runner.Until("OCR backoff", func() bool { return retrying("ocr") })
	app.Stop()
	check.That(recoveryCount(db, "document_images") == 0 && recoveryCount(db, "latency_samples") == 0, "partial OCR checkpoint")
	lib.Fixtures(nil)
	check.Must(db.Exec(`CREATE TRIGGER interrupted BEFORE INSERT ON document_chunks
        BEGIN SELECT RAISE(ABORT,'interrupted indexing'); END;`))
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	runner.UntilWithin("indexing backoff", 4*time.Second, func() bool { return retrying("index") })
	app.Stop()
	check.That(recoveryCount(db, "document_images") == 1 && recoveryCount(db, "document_chunks") == 0, "partial index checkpoint")
	check.Must(db.Exec("DROP TRIGGER interrupted"))

	// A second OCR pass would now fail. Interrupt the first embedding.
	lib.Fixtures(Object{doc.Key(): broken})
	embeddings := &lib.Runtime.Embeddings
	before := len(embeddings.Calls())
	paused := embeddings.PauseNext()
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	var inference *fixtures.Release
	select {
	case inference = <-paused:
	case <-time.After(4 * time.Second):
		check.That(false, "embedding did not start")
	}
	check.Expect(recoveryCount(db, "ingest_jobs"), 0, "ingestion jobs after index checkpoint")
	check.Expect(app.JSON("/metrics")["pending_chunks"], 1, "pending chunks during embedding")
	path := fmt.Sprintf("/documents/%d", id)
	detail := app.JSON(path)
	check.That(detail["status"] == "ready" && detail["processing_stage"] == "indexing", "text unavailable during indexing")
	check.Expect(detail["content"], doc.Record["markdown"], "checkpointed content")
	check.Expect(check.Rows(app.JSON("/documents")["documents"])[0]["processing_stage"], "indexing", "listed processing stage")
	app.Stop()
	waitReleaseClosed(inference, 5*time.Second)
	app = runner.Start(root, lib.Runtime.URL)
	defer app.Stop()
	app.Wait(1, 30)
	check.Expect(len(embeddings.Calls()), before+2, "recovered embedding calls")
	detail = app.JSON(path)
	_, present := detail["processing_stage"]
	_, listed := check.Rows(app.JSON("/documents")["documents"])[0]["processing_stage"]
	check.That(!present && !listed, "processing stage left after indexing")
	check.Expect(detail["content"], doc.Record["markdown"], "recovered content")
	check.Expect(detail["page_ranges"], []Object{{"page": 1, "start": 0, "end": utf8.RuneCountInString(check.String(detail["content"]))}}, "recovered page ranges")
	check.Expect(runner.Scalar[int](db, "SELECT count(*) FROM latency_samples WHERE name='ocr'"), 1, "OCR sample count")
	app.Audit()
	fmt.Println("ok   invalid crop retry, indexing rollback and interrupted embedding without repeat OCR")
}

func uploadDuringBackoff(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "preemption"), lib.Runtime.URL)
	defer app.Stop()
	doc := lib.Doc("ledger")
	broken := check.Decode[Object](check.JSON(doc.Record))
	check.Rows(broken["page_ranges"])[1]["start"] = 1
	lib.Fixtures(Object{doc.Key(): broken})
	defer lib.Fixtures(nil)
	db := recoveryDB(app)
	defer db.Close()
	firstRetryAfter(db, time.Minute)
	created := app.UploadDetail(doc)
	delayed := check.Int(created["id"])
	sleeping := func() bool {
		return runner.Scalar[bool](db, `SELECT EXISTS(SELECT 1 FROM ingest_jobs
            WHERE document_id=? AND attempts=1 AND retry_at>unixepoch('subsec'))`, delayed)
	}
	runner.Until("persisted backoff", sleeping)
	list := app.JSON("/documents")
	path := fmt.Sprintf("/documents/%d", delayed)
	unpublished := app.JSON(path)
	for _, entry := range []Object{created, check.Rows(list["documents"])[0], unpublished} {
		check.That(check.Int(entry["id"]) == delayed && entry["original"] == true, "original unavailable during OCR")
		check.That(entry["mime"] == "application/pdf" && check.Int(entry["pages"]) == 2, "missing PDF dimensions")
		check.That(entry["status"] == "processing" && entry["processing_stage"] == "ocr", "missing OCR progress")
	}
	check.Expect(unpublished["content"], "", "unpublished text")
	check.Expect(unpublished["page_ranges"], []Object{}, "unpublished ranges")
	check.That(bytes.Equal(app.Do(app.Get(path+"/file"), 200).Body, doc.Bytes), "changed original while processing")
	preview := app.Do(app.Get(path+"/thumbnail?page=2&width=96"), 200)
	check.Expect(preview.Header.Get("Content-Type"), "image/jpeg", "early preview")
	scanImage(preview.Body)
	lib.Fixtures(nil)
	fresh := app.Upload(lib.Doc("hotel"))
	runner.UntilWithin("upload interrupting backoff", 3*time.Second, func() bool {
		return runner.Scalar[bool](db, "SELECT EXISTS(SELECT 1 FROM document_chunks WHERE document_id=? AND vector IS NOT NULL)", fresh)
	})
	check.That(sleeping(), "unrelated upload bypassed delayed job's deadline")
	app.Delete(delayed)
	app.Wait(1, 30)
	app.Audit()
	fmt.Println("ok   PDF preview before OCR and fresh upload during persisted backoff")
}

func deleteDuringOCR(lib *runner.Library) {
	app := runner.Start(filepath.Join(lib.Root, "delete-in-flight"), lib.Runtime.URL)
	defer app.Stop()
	doc := lib.Doc("bicycle")
	lib.Fixtures(Object{doc.Key(): blockedFixture(doc)})
	defer lib.Fixtures(nil)
	id := app.Upload(doc)
	paused := lib.Runtime.BlockedOCR(app.PID())
	app.Delete(id)
	paused.Resume()
	next := app.Upload(lib.Doc("hotel"))
	check.That(next > id, "deleted document ID reused")
	app.Wait(1, 30)
	runner.Until("discarded OCR image cleanup", func() bool { return check.Catch(app.Audit) == nil })
	app.Do(app.Get(fmt.Sprintf("/documents/%d", id)), 404)
	db := app.DB()
	defer db.Close()
	check.Expect(recoveryCount(db, "document_images"), 0, "late OCR image count")
	fmt.Println("ok   deletion during OCR discards late results and preserves monotonic IDs")
}

func manyFigures(lib *runner.Library) {
	doc := lib.Doc("hotel")
	var text strings.Builder
	text.WriteString("# Figures\n")
	var figures []Object
	for order := range 66 {
		data := fixtures.Stamp([3]byte{byte(order % 65), 24, 77})
		src := strings.Replace(fixtures.StampPath, "000_img", fmt.Sprintf("%03d_img", order), 1)
		fmt.Fprintf(&text, "\n![figure](%s)\n", src)
		figures = append(figures, Object{"page": 1, "order": order, "png": fixtures.Integers(data)})
	}
	lib.Fixtures(Object{doc.Key(): Object{"pages": 1, "markdown": text.String(), "figures": figures}})
	defer lib.Fixtures(nil)
	app := runner.Start(filepath.Join(lib.Root, "gallery"), lib.Runtime.URL)
	defer app.Stop()
	id := app.Upload(doc)
	app.Wait(1, 30)
	response := app.JSON(fmt.Sprintf("/documents/%d", id))
	check.Expect(len(check.Array(response["images"])), 66, "gallery references")
	db := app.DB()
	defer db.Close()
	check.Expect(runner.Scalar[int](db, "SELECT count(DISTINCT sha256) FROM document_images"), 65, "distinct PNGs")
	app.Audit()
	fmt.Println("ok   66 image links, 65 distinct verified files")
}
