// Package server is Detective's own HTTP server: /healthz for container health checks, /metrics for Prometheus,
// /status for people and /api for findings and feedback. It can serve TLS, require client certificates and require
// Basic or Bearer auth, so it needs no reverse proxy to be safe.
package server

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/finding"
)

// API is what /api serves: findings and feedback on them.
type API interface {
	Findings(ctx context.Context, since time.Duration) ([]finding.Finding, error)
	// Finding returns a finding by its ID or short ID, and the case behind it.
	Finding(ctx context.Context, id string) (finding.Finding, any, error)
	Feedback(ctx context.Context, id, feedback, note string) error
}

// ErrNotFound is what API returns for a finding that doesn't exist.
var ErrNotFound = errors.New("not found")

// Server serves the endpoints.
type Server struct {
	srv *http.Server
	ln  net.Listener
	cfg config.Server
}

// New returns a server for cfg. health returns nil while Detective is healthy; status returns what /status shows;
// api serves /api, and may be nil. Neither /status nor /metrics includes log content.
func New(cfg config.Server, reg *prometheus.Registry, health func() error, status func() any, api API) (*Server, error) {
	s := &Server{cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if err := health(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	metrics := promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
	if cfg.AuthMetrics() {
		metrics = s.auth(metrics)
	}
	mux.Handle("GET /metrics", metrics)
	mux.Handle("GET /status", s.auth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status()) })))
	if api != nil {
		mux.Handle("GET /api/findings", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			since := 7 * 24 * time.Hour
			if v := r.URL.Query().Get("since"); v != "" {
				d, err := time.ParseDuration(v)
				if err != nil {
					http.Error(w, "since: want a duration such as 24h", http.StatusBadRequest)
					return
				}
				since = d
			}
			fs, err := api.Findings(r.Context(), since)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, fs)
		})))
		mux.Handle("GET /api/findings/{id}", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, cs, err := api.Finding(r.Context(), r.PathValue("id"))
			if !found(w, err) {
				return
			}
			writeJSON(w, map[string]any{"finding": f, "case": cs})
		})))
		mux.Handle("POST /api/findings/{id}/feedback", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Feedback string `json:"feedback"`
				Note     string `json:"note"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || !slices.Contains(finding.Feedbacks, body.Feedback) {
				http.Error(w, `want {"feedback": "`+strings.Join(finding.Feedbacks, `" | "`)+`", "note": "…"}`, http.StatusBadRequest)
				return
			}
			if !found(w, api.Feedback(r.Context(), r.PathValue("id"), body.Feedback, body.Note)) {
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})))
	}
	s.srv = &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if cfg.TLS != nil {
		tc, err := tlsConfig(cfg.TLS)
		if err != nil {
			return nil, err
		}
		s.srv.TLSConfig = tc
	}
	return s, nil
}

func found(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "no such finding", http.StatusNotFound)
		return false
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// auth requires a verified client certificate when the server names a CA for them, and the configured credential
// when there is one. With neither, it lets everything through.
func (s *Server) auth(next http.Handler) http.Handler {
	a := s.cfg.Auth
	certs := s.cfg.TLS != nil && s.cfg.TLS.ClientCAFile != ""
	if a == nil && !certs {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if certs && (r.TLS == nil || len(r.TLS.VerifiedChains) == 0) {
			http.Error(w, "a client certificate is required", http.StatusUnauthorized)
			return
		}
		if a == nil {
			next.ServeHTTP(w, r)
			return
		}
		var ok bool
		var err error
		if a.BasicAuth != nil {
			user, pass, given := r.BasicAuth()
			want, rerr := secret(a.BasicAuth.PasswordFile)
			ok, err = given && equal(user, a.BasicAuth.Username) && equal(pass, want), rerr
			w.Header().Set("WWW-Authenticate", `Basic realm="detective"`)
		} else {
			token, given := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			want, rerr := secret(a.BearerTokenFile)
			ok, err = given && equal(token, want), rerr
		}
		if err != nil {
			slog.Error("server auth: can't read the credential", "err", err)
			http.Error(w, "the server can't read its credential", http.StatusInternalServerError)
			return
		}
		if !ok {
			http.Error(w, "unauthorised", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// secret reads a credential file, so rotating it needs no restart.
func secret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// tlsConfig serves the certificate in t, read again when its files change, and requires client certificates when
// t names a CA for them.
func tlsConfig(t *config.ServerTLS) (*tls.Config, error) {
	kp := &keyPair{cert: t.CertFile, key: t.KeyFile}
	if _, err := kp.get(nil); err != nil {
		return nil, fmt.Errorf("server.tls: %w", err)
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: kp.get}
	if t.ClientCAFile != "" {
		pem, err := os.ReadFile(t.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("server.tls.client_ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("server.tls.client_ca_file: %s has no PEM certificate", t.ClientCAFile)
		}
		// Verified when given; required by auth on everything but /healthz, which container health checks reach
		// without one.
		tc.ClientCAs, tc.ClientAuth = pool, tls.VerifyClientCertIfGiven
	}
	return tc, nil
}

// keyPair loads a certificate and key, again when either file changes.
type keyPair struct {
	cert, key string
	mu        sync.Mutex
	loaded    *tls.Certificate
	stamp     string
}

func (k *keyPair) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	stamp := ""
	for _, p := range []string{k.cert, k.key} {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		stamp += fi.ModTime().String() + fmt.Sprint(fi.Size())
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.loaded != nil && stamp == k.stamp {
		return k.loaded, nil
	}
	c, err := tls.LoadX509KeyPair(k.cert, k.key)
	if err != nil {
		return nil, err
	}
	k.loaded, k.stamp = &c, stamp
	return k.loaded, nil
}

// Start listens and serves in the background.
func (s *Server) Start(ctx context.Context) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	s.ln = ln
	if s.srv.TLSConfig != nil {
		ln = tls.NewListener(ln, s.srv.TLSConfig)
	}
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP server stopped", "err", err)
		}
	}()
	return nil
}

// Addr returns the address the server listens on.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Shutdown stops the server, waiting for requests in flight.
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }
