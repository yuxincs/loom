package regressions

import (
	"fmt"
	"time"

	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

// Serialized by design. Some checks assert exact metrics or model calls, and
// destructive cases create their own independent library and process.
func Run(lib *runner.Library) {
	checks := []struct {
		name string
		run  func(*runner.Library)
	}{
		{"configuration", configuration},
		{"documents", documents},
		{"search", search},
		{"metrics", metrics},
		{"models", models},
		{"settings", settings},
		{"legacy", legacy},
		{"recognition", recognition},
		{"fallbacks", fallbacks},
		{"provider disconnect", providerDisconnect},
		{"stalled embedding", stalledEmbedding},
		{"upstream disconnect", upstreamDisconnect},
		{"search pool", searchPool},
		{"BM25", bm25},
		{"duplicates", duplicates},
		{"editing", editing},
		{"filenames", filenames},
		{"orientation", orientation},
		{"reprocess", reprocess},
		{"recovery", recovery},
		{"schema migrations", migrations},
		{"collections", collections},
		{"workflows", workflows},
		{"webhook destinations", webhookDestinations},
		{"mobile", mobile},
	}
	for _, test := range checks {
		started := time.Now()
		check.Run("HTTP "+test.name, func() { test.run(lib) })
		fmt.Printf("[http] passed %s (%.2fs)\n", test.name, time.Since(started).Seconds())
	}
	lib.Backend.Audit()
}
