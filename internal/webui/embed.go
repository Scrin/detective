//go:build embed

package webui

import (
	"embed"
	"io/fs"
	"net/http"
)

// dist is Vite's build of web/. Building with -tags embed needs it: run `npm run build` in web/ first.
//
//go:embed all:dist
var dist embed.FS

// Handler serves the web UI built into this binary.
func Handler() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // dist is a valid, embedded directory
	}
	return NewHandler(sub)
}
