package webui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Scrin/detective/internal/webui"
)

func TestHandler(t *testing.T) {
	h := webui.NewHandler(fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html><title>index</title>")},
		"favicon.svg":          {Data: []byte("<svg/>")},
		"assets/index-abc1.js": {Data: []byte("console.log(1)")},
	})
	for _, tc := range []struct {
		path, want, cache, contentType string
		code                           int
	}{
		{"/", "index", "no-cache", "text/html", 200},
		{"/findings/3825ad4d", "index", "no-cache", "text/html", 200},
		{"/index.html", "index", "no-cache", "text/html", 200},
		{"/assets", "index", "no-cache", "text/html", 200},
		{"/assets/index-abc1.js", "console.log", "public, max-age=31536000, immutable", "javascript", 200},
		{"/favicon.svg", "<svg", "no-cache", "image/svg+xml", 200},
		{"/assets/gone-9f8e.js", "", "", "", 404},
		{"/robots.txt", "", "", "", 404},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		body, _ := io.ReadAll(rec.Body)
		if rec.Code != tc.code {
			t.Errorf("%s: %d, want %d", tc.path, rec.Code, tc.code)
			continue
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s: no Content-Security-Policy", tc.path)
		}
		if tc.code != 200 {
			continue
		}
		if !strings.Contains(string(body), tc.want) || rec.Header().Get("Cache-Control") != tc.cache || !strings.Contains(rec.Header().Get("Content-Type"), tc.contentType) {
			t.Errorf("%s: %q, Cache-Control %q, Content-Type %q; want %q, %q, %q", tc.path, body, rec.Header().Get("Cache-Control"),
				rec.Header().Get("Content-Type"), tc.want, tc.cache, tc.contentType)
		}
	}
	missing := webui.NewHandler(fstest.MapFS{})
	rec := httptest.NewRecorder()
	missing.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "npm run build") {
		t.Errorf("a build without index.html: %d %q, want a 500 that says how to fix it", rec.Code, rec.Body)
	}
}
