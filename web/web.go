// Package web is the browser UI that `pitlane serve` serves at /: a React app built by Vite into
// web/dist and embedded in the binary. web/dist is committed, so `go build` needs no Node; CI
// rebuilds it (npm ci && npm run build, or `make ui`) and fails when the committed copy differs.
//
// The UI has no private endpoints: it calls the public /v1 API, authenticated by the session
// cookie that POST /v1/session sets.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:generate sh -c "npm ci && npm run build"

//go:embed all:dist
var dist embed.FS

// Handler serves the built UI:
//   - files under /assets/ have content hashes in their names and are cached for a year;
//   - every other file (index.html, theme.js, favicon.svg) is revalidated on each load;
//   - a missing file under /assets/ is a 404 (a stale page asking for an old build's chunk);
//   - any other GET path is a client-side route and gets index.html, so deep links such as
//     /jobs/<id> or /projects/my.app work.
func Handler() http.Handler {
	root, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" || name == "index.html" {
			serveIndex(w, r, root)
			return
		}
		if st, err := fs.Stat(root, name); err == nil && !st.IsDir() {
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			http.ServeFileFS(w, r, root, name)
			return
		}
		if strings.HasPrefix(name, "assets/") {
			w.Header().Set("Cache-Control", "no-cache")
			http.NotFound(w, r)
			return
		}
		serveIndex(w, r, root)
	})
}

func serveIndex(w http.ResponseWriter, r *http.Request, root fs.FS) {
	b, err := fs.ReadFile(root, "index.html")
	if err != nil {
		http.Error(w, "the web UI was not built into this binary (run `make ui`)", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return
	}
	w.Write(b)
}
