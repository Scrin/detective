package testutil

import (
	"crypto/subtle"
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ClientCertMode is how a test server treats client certificates.
type ClientCertMode int

const (
	// NoClientCert doesn't ask for one.
	NoClientCert ClientCertMode = iota
	// RequireClientCert fails the TLS handshake without a valid client certificate, as Go and Envoy do.
	RequireClientCert
	// NginxClientCert asks for a certificate during the handshake but answers a missing or invalid one
	// with nginx's 400 pages, as ssl_verify_client does.
	NginxClientCert
)

// ServerOptions configure a test HTTPS server in front of a handler.
type ServerOptions struct {
	// Prefix is a path prefix the handler is served under, as by a reverse proxy.
	Prefix string
	// ClientCA verifies client certificates; Mode says what happens without one.
	ClientCA *CA
	Mode     ClientCertMode
	// BasicUser and BasicPassword require Basic auth when set.
	BasicUser, BasicPassword string
	// Bearer requires this Bearer token when set.
	Bearer string
	// Plain serves HTTP instead of HTTPS.
	Plain bool
}

// NewServer starts an HTTPS server with a certificate from ca, enforcing opts in front of h.
// When both Basic and Bearer are set, either is accepted.
func NewServer(t testing.TB, ca *CA, opts ServerOptions, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(guard(opts, h))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if opts.Plain {
		srv.Start()
		t.Cleanup(srv.Close)
		return srv
	}
	tc := &tls.Config{Certificates: []tls.Certificate{ca.Server(t).TLS}, MinVersion: tls.VersionTLS12}
	if opts.ClientCA != nil {
		tc.ClientCAs = opts.ClientCA.Pool()
		switch opts.Mode {
		case RequireClientCert:
			tc.ClientAuth = tls.RequireAndVerifyClientCert
		case NginxClientCert:
			tc.ClientAuth = tls.RequestClientCert
		}
	}
	srv.TLS = tc
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func guard(opts ServerOptions, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opts.ClientCA != nil && opts.Mode == NginxClientCert {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				nginx400(w, "No required SSL certificate was sent")
				return
			}
			if _, err := r.TLS.PeerCertificates[0].Verify(x509VerifyOptions(opts.ClientCA)); err != nil {
				nginx400(w, "The SSL certificate error")
				return
			}
		}
		if opts.BasicUser != "" || opts.Bearer != "" {
			if !authorized(opts, r) {
				if opts.BasicUser != "" {
					w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				} else {
					w.Header().Set("WWW-Authenticate", `Bearer`)
				}
				http.Error(w, "401 Authorization Required", http.StatusUnauthorized)
				return
			}
		}
		if opts.Prefix != "" {
			if !strings.HasPrefix(r.URL.Path, opts.Prefix+"/") {
				http.NotFound(w, r)
				return
			}
			http.StripPrefix(opts.Prefix, h).ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func authorized(opts ServerOptions, r *http.Request) bool {
	if opts.BasicUser != "" {
		if u, p, ok := r.BasicAuth(); ok && equal(u, opts.BasicUser) && equal(p, opts.BasicPassword) {
			return true
		}
	}
	if opts.Bearer != "" {
		if equal(r.Header.Get("Authorization"), "Bearer "+opts.Bearer) {
			return true
		}
	}
	return false
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func nginx400(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte("<html>\r\n<head><title>400 " + msg + "</title></head>\r\n<body>\r\n<center><h1>400 Bad Request</h1></center>\r\n<center>" + msg + "</center>\r\n<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n"))
}
