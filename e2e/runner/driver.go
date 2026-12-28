package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"time"

	"github.com/google/uuid"
	"github.com/yuxincs/loom/e2e/internal/check"
)

type answer struct {
	Seq    *int   `json:"seq"`
	Result Object `json:"result"`
}

type exchange struct {
	answer
	reply chan Object
	done  <-chan struct{}
}

type remote struct {
	target   string
	seq      int
	pending  exchange
	requests chan exchange
	exited   chan struct{}
	status   error
}

// The first POST acknowledges startup. Each subsequent request submits the
// previous action's observation and waits for exactly one new action.
func (d *remote) handle(w http.ResponseWriter, r *http.Request) {
	var a answer
	if !check.DecodeRequest(r, &a) || a.Seq == nil || a.Result == nil {
		w.WriteHeader(400)
		return
	}
	req := exchange{a, make(chan Object), r.Context().Done()}
	select {
	case d.requests <- req:
	default:
		w.WriteHeader(409)
		return
	}
	select {
	case <-req.done:
	case msg := <-req.reply:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(msg)
	}
}

func (d *remote) receive(timeout time.Duration) Object {
	select {
	case req := <-d.requests:
		check.That(*req.Seq == d.seq, "expected %s action %d, received reply %d", d.target, d.seq, *req.Seq)
		d.pending = req
		return req.Result
	case <-d.exited:
		check.That(false, "%s exited before completing the shared scenarios (%v)", d.target, d.status)
	case <-time.After(timeout):
		check.That(false, "%s adapter timed out on action %d", d.target, d.seq)
	}
	return nil
}

func (d *remote) reply(message Object) {
	select {
	case d.pending.reply <- message:
	case <-d.pending.done:
		check.That(false, "%s driver disconnected", d.target)
	case <-d.exited:
		check.That(false, "%s driver exited: %v", d.target, d.status)
	}
}

func (d *remote) perform(scenario string, input Object) Object {
	d.seq++
	d.reply(Object{"seq": d.seq, "scenario": scenario, "input": input})
	return d.receive(2 * time.Minute)
}

func Drive(cmd *exec.Cmd, target string, lib *Library, suite *Suite) {
	variable := "LOOM_DRIVER_URL"
	if target == "iphone" || target == "ipad" {
		variable = "TEST_RUNNER_LOOM_DRIVER_URL"
	} else {
		check.That(target == "web", "unknown target %s", target)
	}
	d := &remote{target: target, requests: make(chan exchange, 1), exited: make(chan struct{})}
	path := "/" + uuid.NewString() + "/" + target
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+path, d.handle)
	server := httptest.NewServer(mux)
	defer server.Close()
	defer server.CloseClientConnections()
	cmd.Env = append(cmd.Environ(), variable+"="+server.URL+path)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	check.OK(cmd.Start())
	go func() { d.status = cmd.Wait(); close(d.exited) }()
	defer func() { _ = cmd.Process.Kill(); <-d.exited }()
	d.receive(15 * time.Minute)
	Run(target, lib, suite, d.perform)
	d.reply(Object{"done": true})
	<-d.exited
	check.OK(d.status)
}
