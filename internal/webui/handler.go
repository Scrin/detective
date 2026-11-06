// Package webui serves the web UI: the static files Vite builds from web/ into dist/, embedded in the binary when
// it's built with -tags embed. Without the tag, Handler returns nil and the binary has no UI.
package webui

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// csp allows the UI only its own files and API. Vite's build has no inline scripts, and Tailwind's output is a
// stylesheet file, so nothing needs an exception.
const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// NewHandler serves the built UI in fsys. Files are served as they are: hashed assets cached for a year, the rest
// revalidated. A missing path with a file extension is a 404; any other path gets index.html, so the UI's own
// router decides what it shows.
func NewHandler(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name != "" && name != "index.html" {
			// fs.FS takes only unrooted paths without "..", and path.Clean of a rooted path has removed them, so name
			// can't leave fsys.
			if fi, err := fs.Stat(fsys, name); err == nil && !fi.IsDir() {
				cache := "no-cache"
				if strings.HasPrefix(name, "assets/") {
					cache = "public, max-age=31536000, immutable"
				}
				w.Header().Set("Cache-Control", cache)
				http.ServeFileFS(w, r, fsys, name) //nolint:gosec // name can't leave fsys, see above
				return
			}
			if path.Ext(name) != "" {
				http.NotFound(w, r)
				return
			}
		}
		index, err := fs.ReadFile(fsys, "index.html")
		if err != nil {
			http.Error(w, "this build's web UI has no index.html; rebuild it with `npm run build` in web/", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}
