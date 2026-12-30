//go:build loomembed

// Package loom makes the web app and public API documentation available to the server.
package loom

import (
	"embed"
	"net/http"
)

// Only include generated public files. In particular, never embed api/ai.json
// or unrelated files left over from a previous documentation build.
//
//go:embed frontend/dist/index.html frontend/dist/assets frontend/dist/pdfjs
//go:embed api/dist/index.html api/dist/core.json api/dist/swagger-ui.css api/dist/swagger-ui-bundle.js api/dist/LICENSE
var assets embed.FS

// OpenAsset reads exclusively from the bundle, regardless of the working directory.
func OpenAsset(dir, name string) (http.File, error) {
	return http.FS(assets).Open(dir + "/" + name)
}
