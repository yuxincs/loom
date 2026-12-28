// Package web launches Playwright against the worker's disposable backend.
package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

func Run(lib *runner.Library, suite *runner.Suite) {
	origin, ok := strings.CutSuffix(lib.Backend.URL, runner.APIPrefix)
	check.That(ok, "missing browser origin")
	cmd := exec.Command("npm", "--offline", "--no-update-notifier", "test", "--")
	cmd.Dir = "e2e/web"
	cmd.Env = append(cmd.Environ(),
		"LOOM_TEST_ROOT="+lib.Root,
		"LOOM_TEST_URL="+origin,
		"PW_TEST_CACHE_DIR="+filepath.Join(lib.Root, "transform-cache"),
		"npm_config_logs_dir="+filepath.Join(lib.Root, "npm-logs"),
	)
	const shared = "Loom scenario driver$"
	if !suite.Diagnostics {
		cmd.Args = append(cmd.Args, "--grep", shared)
	} else if pattern, ok := os.LookupEnv("E2E_WEB_GREP"); ok {
		cmd.Args = append(cmd.Args, "--grep", shared+"|(?:"+pattern+")")
	}
	runner.Drive(cmd, "web", lib, suite)
	lib.VerifyCorpus()
}
