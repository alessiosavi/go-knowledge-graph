// Package webui serves gkg's embedded web UI: a dependency-free, read-only
// viewer over the existing REST endpoints (search, entity cards with
// evidence, documents, one-hop traversal) plus the explicit ingest box.
// The UI ships inside the binary and works fully offline.
package webui

import (
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
)

// assets holds the static UI; the whole directory ships in the binary.
//
//go:embed assets
var assets embed.FS

// Handler serves the embedded UI rooted at "/", so the caller mounts it
// under a prefix (internal/api strips "/ui/"). The root path serves
// index.html; unknown assets answer 404. The returned handler is stateless
// and safe for concurrent use.
func Handler() http.Handler {
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		// The subtree is a compile-time constant: unreachable.
		panic(err)
	}
	app, err := fs.ReadFile(sub, "app.js")
	if err != nil {
		panic(err)
	}
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(app))
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "app.js" || r.URL.Path == "/app.js" {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("ETag", tag)
		}
		files.ServeHTTP(w, r)
	})
}
