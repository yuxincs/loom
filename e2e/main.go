// Command e2e validates one shared suite, builds the fixture backend once and
// runs independent client supervisors in parallel. Each worker's journeys and
// diagnostics stay serial. A supervisor owns cleanup even if a worker crashes.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	client "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/http/regressions"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/ios"
	"github.com/yuxincs/loom/e2e/runner"
	"github.com/yuxincs/loom/e2e/web"
)

const usage = `go run ./e2e [--http] [--web] [--ios] [--scenario ID ...] [--scenarios-only] [--search-corpus] [--strict-ranking] [--list]
Runs all clients in parallel and each client's scenarios serially.
--list            Validate and list shared scenarios without launching clients
--scenario ID     Run setup and a workflow on all selected clients (repeatable)
--search-corpus   Upload the larger search corpus and run the labeled queries
--strict-ranking  Require ideal final order on every labeled search (implies --search-corpus)
--scenarios-only  Run shared workflows without client diagnostics`

var all = []string{"http", "web", "ios"}

func targets(client string) []string {
	if client == "ios" {
		return []string{"iphone", "ipad"}
	}
	return []string{client}
}

func parse(args []string) ([]string, *runner.Suite) {
	var clients, ids []string
	var list, sharedOnly, searchCorpus, strict bool
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch arg {
		case "--list":
			list = true
		case "--scenario":
			check.That(len(args) > 0, "--scenario requires a scenario ID")
			ids = append(ids, args[0])
			args = args[1:]
		case "--search-corpus":
			searchCorpus = true
		case "--strict-ranking":
			searchCorpus = true
			strict = true
		case "--scenarios-only":
			sharedOnly = true
		case "--http", "--web", "--ios", "--web-ui", "--ios-ui":
			name := strings.TrimSuffix(strings.TrimPrefix(arg, "--"), "-ui")
			if !slices.Contains(clients, name) {
				clients = append(clients, name)
			}
		case "--all", "--nocapture", "--test-threads=1", "--quiet", "-q":
		case "--help", "-h":
			fmt.Println(usage)
			return nil, nil
		default:
			check.That(false, "unknown argument %q. Use go run ./e2e --help", arg)
		}
	}
	suite := runner.Load(ids, sharedOnly, searchCorpus)
	suite.StrictRanking = strict
	if list {
		for _, s := range suite.Scenarios {
			kind := ""
			if s.Setup {
				kind = ", shared setup"
			}
			fmt.Printf("%-20s %s (%d steps%s)\n", s.ID, s.Name, len(s.Steps), kind)
		}
		return nil, suite
	}
	if len(clients) == 0 {
		clients = all
	}
	return clients, suite
}

func main() {
	if err := check.Catch(run); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() {
	if root := os.Getenv("LOOM_E2E_WORKER"); root != "" {
		worker(internalClient(), root)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if os.Getenv("LOOM_E2E_BUILD") == "1" {
		ownBuild(ctx)
		return
	}
	if launcher := os.Getenv("LOOM_E2E_LAUNCHER"); launcher != "" {
		supervise(ctx, internalClient(), check.Must(strconv.Atoi(launcher)))
		return
	}
	clients, suite := parse(os.Args[1:])
	if len(clients) == 0 {
		return
	}
	start := time.Now()
	binary, release := buildBackend(ctx)
	defer release()
	selection := check.JSON(suite)
	var columns []string
	results := make(chan result, len(clients))
	for _, name := range clients {
		columns = append(columns, targets(name)...)
		go func() {
			r := result{client: name}
			r.err = check.Catch(func() { r.launch(ctx, binary, selection) })
			results <- r
		}()
	}
	var report runner.Report
	var failed []string
	for range clients {
		r := <-results
		if err := errors.Join(r.err, report.Collect(&r.log)); err != nil {
			fmt.Fprintf(os.Stderr, "[%s] %v\n", r.client, err)
			failed = append(failed, r.client)
		}
	}
	elapsed := time.Since(start).Seconds()
	coverage := report.Show(suite, columns)
	check.That(len(failed) == 0, "Loom E2E failed after %.2fs: %s", elapsed, strings.Join(failed, ", "))
	check.OK(coverage)
	check.OK(ctx.Err())
	fmt.Printf("Loom E2E passed in %.2fs (shared scenarios: %d, targets: %d)\n", elapsed, len(suite.Scenarios), len(columns))
}

func testDir(label string) string {
	root := check.Must(os.MkdirTemp("", "loom-e2e-"+label+"-"))
	path, err := filepath.EvalSymlinks(root)
	if err != nil {
		_ = os.RemoveAll(root)
		check.OK(err)
	}
	return path
}

func internalClient() string {
	name := os.Getenv("LOOM_E2E_CLIENT")
	check.That(slices.Contains(all, name), "invalid test client")
	return name
}

func child(name, binary string) *exec.Cmd {
	cmd := exec.Command(check.Must(os.Executable()))
	cmd.Env = append(runner.CleanEnv(), "LOOM_E2E_CLIENT="+name, "LOOM_E2E_BINARY="+binary)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

type result struct {
	client string
	log    bytes.Buffer
	err    error
}

func (r *result) launch(ctx context.Context, binary string, selection []byte) {
	start := time.Now()
	fmt.Fprintf(os.Stderr, "[%s] starting isolated library\n", r.client)
	cmd := child(r.client, binary)
	cmd.Env = append(cmd.Env, "LOOM_E2E_LAUNCHER="+strconv.Itoa(os.Getpid()))
	cmd.Stdin = bytes.NewReader(selection)
	cmd.Stdout = &r.log
	check.OK(cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		check.OK(errors.Join(ctx.Err(), <-done))
	case err := <-done:
		check.That(err == nil, "failed after %.2fs (%v)", time.Since(start).Seconds(), err)
	}
	fmt.Printf("[%s] passed in %.2fs\n", r.client, time.Since(start).Seconds())
}

// The supervisor can survive both a killed launcher and a killed worker.
// Its process group is separate from the worker and all its subprocesses.
func supervise(ctx context.Context, name string, parent int) {
	check.That(parent > 0 && os.Getppid() == parent, "launcher disappeared")
	root := testDir(name)
	defer func() { check.OK(os.RemoveAll(root)) }()
	if name == "ios" {
		defer ios.Cleanup(root)
	}
	check.OK(os.WriteFile(filepath.Join(root, ".test-only"), nil, 0600))
	cmd := child(name, runner.Binary())
	cmd.Env = append(cmd.Env, "LOOM_E2E_WORKER="+root, "TMPDIR="+root)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stderr
	check.OK(cmd.Start())
	exited := make(chan struct{})
	var status error
	go func() { status = cmd.Wait(); close(exited) }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
running:
	for {
		select {
		case <-exited:
			break running
		case <-ctx.Done():
			break running
		case <-ticker.C:
			if os.Getppid() != parent {
				break running
			}
		}
	}
	// Give Playwright and Xcode time to stop before a forced group kill.
	group := -cmd.Process.Pid
	if syscall.Kill(group, syscall.SIGTERM) == nil {
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(group, 0) == nil {
			if time.Now().After(deadline) {
				_ = syscall.Kill(group, syscall.SIGKILL)
				break
			}
			<-ticker.C
		}
	}
	<-exited
	if data, err := os.ReadFile(filepath.Join(root, runner.ReportFile)); !os.IsNotExist(err) {
		check.OK(err)
		// A launcher killed during cleanup leaves a broken report pipe.
		// Return its write error through the normal path so defers still run.
		signal.Ignore(syscall.SIGPIPE)
		check.Must(os.Stdout.Write(data))
	}
	check.OK(ctx.Err())
	check.That(status == nil, "%s tests failed (%v)", name, status)
}

func worker(name, root string) {
	info := check.Must(os.Lstat(filepath.Join(root, ".test-only")))
	check.That(info.Mode().IsRegular(), "missing test sandbox")
	suite := check.Strict[runner.Suite](check.Must(io.ReadAll(os.Stdin)))
	for _, target := range targets(name) {
		check.Run(target, func() {
			dir := "library"
			if name == "ios" {
				dir = target
			}
			var settings map[string]string
			if name == "web" && suite.Diagnostics {
				var closeHooks func()
				settings, closeHooks = web.Webhooks()
				defer closeHooks()
			}
			lib := runner.ForScenarios(root, dir, &suite, settings)
			defer lib.Close()
			switch name {
			case "http":
				s := client.Session{Lib: lib}
				runner.Run(target, lib, &suite, func(_ string, input runner.Object) runner.Object { return s.Perform(input) })
			case "web":
				web.Run(lib, &suite)
			case "ios":
				ios.Run(lib, target, &suite)
			}
		})
	}
	if name == "http" && suite.Diagnostics {
		lib := runner.ForRegressions(root)
		defer lib.Close()
		regressions.Run(lib)
	}
}
