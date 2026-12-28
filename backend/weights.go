//go:build !loomfixtures

package main

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// The same manifests drive explicit setup and lazy, offline session
// initialization. The server never fetches weights or libraries itself.
//
//go:embed models.lock
var modelManifest string

//go:embed runtime.lock
var runtimeManifest string

func verifiedFile(path, digest string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != digest {
		return "", fmt.Errorf("SHA-256 mismatch for %s", filepath.Base(path))
	}
	return filepath.Abs(path)
}

func modelPath(root, name string) (string, error) {
	for line := range strings.Lines(modelManifest) {
		if fields := strings.Fields(line); len(fields) == 3 && fields[1] == name {
			return verifiedFile(filepath.Join(root, name), fields[0])
		}
	}
	return "", fmt.Errorf("unknown model %s", name)
}

func runtimePath(root string) (string, error) {
	// Explicit overrides support custom builds on other platforms.
	if path := os.Getenv("LOOM_ONNXRUNTIME"); path != "" {
		return filepath.Abs(path)
	}
	for line := range strings.Lines(runtimeManifest) {
		if fields := strings.Fields(line); len(fields) == 5 && fields[0] == runtime.GOOS+"/"+runtime.GOARCH {
			return verifiedFile(filepath.Join(root, "lib", fields[1]), fields[2])
		}
	}
	return "", fmt.Errorf("set LOOM_ONNXRUNTIME for %s/%s", runtime.GOOS, runtime.GOARCH)
}
