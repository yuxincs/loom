package regressions

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

const (
	disconnectDeadline = 3 * time.Second
	cancelGrace        = 500 * time.Millisecond
)

func providerDisconnect(lib *runner.Library) {
	listener := check.Must(net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}))
	defer listener.Close()
	address := listener.Addr().String()
	endpoint := "http://" + address + "/private-rerank-path"
	app := runner.WithInference(filepath.Join(lib.Root, "dropped-provider"), Object{
		"url": lib.Runtime.URL, "rerank": Object{"url": endpoint},
	})
	defer app.Stop()
	hotel := app.Upload(lib.Doc("hotel"))
	app.Upload(lib.Doc("march"))
	app.Wait(2, 10)

	// Close the connection before the provider can return a status code.
	ctx, cancel := context.WithTimeout(context.Background(), disconnectDeadline)
	defer cancel()
	check.OK(listener.SetDeadline(time.Now().Add(disconnectDeadline)))
	dropped := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.Close()
		}
		dropped <- err
	}()
	hits := app.Do(app.SearchRequest(semantic("lodging")).WithContext(ctx), 200).JSON()
	check.OK(<-dropped)
	top(hits, 2, hotel)
	log := app.Log()
	check.That(strings.Contains(log, "Reranker unavailable"), "missing outage log")
	for _, text := range []string{log, string(check.JSON(hits))} {
		check.That(!strings.Contains(text, address) && !strings.Contains(text, "private-rerank-path"), "provider endpoint leaked after disconnect")
	}
}

func stalledEmbedding(lib *runner.Library) {
	before := lib.Runtime.Reranks.Count()
	arrived := lib.Runtime.Embeddings.PauseNext()
	// Keep the embedder stalled for the full backend timeout. Leave 200ms
	// for local work and loopback on top of the 1300ms provider budget.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	app := lib.Backend
	hits := app.Do(app.SearchRequest(semantic("VIOLET-71")).WithContext(ctx), 200).JSON()
	top(hits, 1, lib.IDs["bicycle"])
	check.Expect(lib.Runtime.Reranks.Count(), before, "rerank after stalled embedding")
	select {
	case held := <-arrived:
		check.Receive(held.Done, cancelGrace, "provider request survived client disconnect")
	case <-ctx.Done():
		check.That(false, "stalled embedding exceeded the search budget")
	}
}

func upstreamDisconnect(lib *runner.Library) {
	for _, stage := range []string{"embedding", "rerank"} {
		for _, connection := range []string{"keep-alive", "close"} {
			check.Run(stage+" "+connection, func() { disconnectAt(lib, stage, connection) })
		}
	}
}

func disconnectAt(lib *runner.Library, stage, connection string) {
	app, rt := lib.Backend, lib.Runtime
	request := func() *http.Request {
		r := app.SearchRequest(semantic("lodging"))
		r.Header.Set("Connection", connection)
		r.Close = connection == "close"
		return r
	}
	expected := rt.Reranks.Count()
	var arrived <-chan *fixtures.Release
	if stage == "embedding" {
		arrived = rt.Embeddings.PauseNext()
	} else {
		arrived = rt.Reranks.PauseNext()
		expected++
	}
	ctx, cancel := context.WithTimeout(context.Background(), disconnectDeadline)
	defer cancel()
	req := request().WithContext(ctx)
	done := make(chan error, 1)
	go func() {
		r, err := app.HTTP.Do(req)
		if r != nil {
			_ = r.Body.Close()
		}
		done <- err
	}()
	select {
	case held := <-arrived:
		select {
		case <-held.Done:
			check.That(false, "provider request already closed")
		default:
		}
		cancel()
		check.Receive(held.Done, cancelGrace, "provider request survived client disconnect")
		check.That(<-done != nil, "search returned despite cancellation")
	case err := <-done:
		check.That(false, "search ended before the model request: %v", err)
	}
	check.Expect(rt.Reranks.Count(), expected, "downstream rerank count")
	fresh, stop := context.WithTimeout(context.Background(), disconnectDeadline)
	defer stop()
	rows := check.Rows(app.Do(request().WithContext(fresh), 200).JSON()["documents"])
	check.That(len(rows) > 0 && check.Int(rows[0]["id"]) == lib.IDs["hotel"], "failed fresh search after disconnect")
}
