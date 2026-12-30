//go:build !loomembed

// Package loom makes the web app and public API documentation available to the server.
package loom

import (
	"net/http"
	"os"
)

// OpenAsset lets development builds pick up rebuilt files without restarting.
func OpenAsset(dir, name string) (http.File, error) {
	return os.OpenInRoot(dir, name)
}
