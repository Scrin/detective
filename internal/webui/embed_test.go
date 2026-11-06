//go:build embed

package webui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/webui"
)

// TestEmbedded checks that a build with -tags embed carries the web UI Vite built.
func TestEmbedded(t *testing.T) {
	h := webui.Handler()
	if h == nil {
		t.Fatal("no web UI in a build with -tags embed")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/findings/3825ad4d", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<div id="root">`) || !strings.Contains(rec.Body.String(), "/assets/") {
		t.Errorf("GET /findings/3825ad4d: %d %q, want the built index.html", rec.Code, rec.Body)
	}
}
