package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// One build serves every client. A separate owner holds its directory until
// the launcher closes the pipe, including when the launcher is killed and
// cannot run its own deferred cleanup.
func buildBackend(ctx context.Context) (string, func()) {
	cmd := exec.Command(check.Must(os.Executable()))
	cmd.Env = append(runner.CleanEnv(), "LOOM_E2E_BUILD=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	pipe := check.Must(cmd.StdinPipe())
	ready := check.Must(cmd.StdoutPipe())
	check.OK(cmd.Start())
	release := func() {
		_ = pipe.Close()
		check.OK(cmd.Wait())
	}
	stop := context.AfterFunc(ctx, func() { _ = pipe.Close() })
	var binary string
	err := json.NewDecoder(ready).Decode(&binary)
	stop()
	if err != nil {
		release()
		check.OK(err)
	}
	return binary, release
}

func ownBuild(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	signal.Ignore(syscall.SIGPIPE)
	root := testDir("build")
	defer func() { check.OK(os.RemoveAll(root)) }()
	binary := filepath.Join(root, "loom")
	cmd := exec.CommandContext(ctx, "go", "build", "-tags", "loomfixtures", "-o", binary, "./backend")
	cmd.Env = append(runner.CleanEnv(), "GOTMPDIR="+root)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	check.OK(cmd.Run())
	check.OK(json.NewEncoder(os.Stdout).Encode(binary))
	<-ctx.Done()
}
