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
func buildBackend(ctx context.Context, withWeb bool) (string, func()) {
	mode := "backend"
	if withWeb {
		mode = "web"
	}
	cmd := exec.Command(check.Must(os.Executable()))
	cmd.Env = append(runner.CleanEnv(), "LOOM_E2E_BUILD="+mode)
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

func ownBuild(ctx context.Context, withWeb bool) {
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
	tags, dir := "loomfixtures", "."
	if withWeb {
		// Build before launching any workers. Their libraries have no dist
		// directories, so Chrome must load the same bundle as a release.
		check.OK(os.WriteFile(filepath.Join(root, ".test-only"), nil, 0600))
		web := exec.CommandContext(ctx, "node", "e2e/web/build.mjs")
		web.Env = append(runner.CleanEnv(), "LOOM_TEST_ROOT="+root, "TMPDIR="+root,
			"npm_config_offline=true", "npm_config_logs_dir="+filepath.Join(root, "npm-logs"))
		runBuild(web)
		tags, dir = tags+",loomembed", root
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-tags", tags, "-o", binary, "./backend")
	cmd.Dir = dir
	cmd.Env = append(runner.CleanEnv(), "GOTMPDIR="+root)
	runBuild(cmd)
	check.OK(json.NewEncoder(os.Stdout).Encode(binary))
	<-ctx.Done()
}

// Stop nested npm, Vite and Go processes before cleaning up a cancelled build.
func runBuild(cmd *exec.Cmd) {
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	check.OK(cmd.Run())
}
