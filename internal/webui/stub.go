//go:build !embed

package webui

import "net/http"

// Handler returns nil: this binary was built without -tags embed, so it has no web UI.
func Handler() http.Handler { return nil }
