package store

import (
	"crypto/tls"

	"github.com/Scrin/detective/internal/conn"
)

// How the store's connections use TLS, from their sslmode.
const (
	TLSVerified   = "verified"   // verify-full: the server's certificate and its name
	TLSCA         = "ca"         // verify-ca, or require with sslrootcert: the certificate, not the name
	TLSUnverified = "unverified" // require: encrypted, but any server will do
	TLSOptional   = "optional"   // prefer or allow: TLS when the server offers it, else plain
	TLSNone       = "none"       // disable
)

// TLS says how the store's connections use TLS: the weakest way any of its hosts is reached.
func (s *Store) TLS() string {
	configs := []*tls.Config{s.conn.TLSConfig}
	for _, f := range s.conn.Fallbacks {
		configs = append(configs, f.TLSConfig)
	}
	plain, encrypted := false, false
	mode := TLSVerified
	for _, c := range configs {
		switch {
		case c == nil:
			plain = true
			continue
		case c.InsecureSkipVerify && c.VerifyPeerCertificate == nil:
			mode = TLSUnverified
		case c.InsecureSkipVerify && mode == TLSVerified:
			mode = TLSCA
		}
		encrypted = true
	}
	switch {
	case plain && encrypted:
		return TLSOptional
	case plain:
		return TLSNone
	}
	return mode
}

// PlainCredential returns the host the store's password goes to without TLS that verifies the server (sslmode
// disable, allow, prefer or require), when that host may be beyond a private network, or "" when there's none.
func (s *Store) PlainCredential() string {
	if s.passwordFile == "" && s.conn.Password == "" {
		return ""
	}
	switch s.TLS() {
	case TLSVerified, TLSCA:
		return ""
	}
	hosts := []string{s.conn.Host}
	for _, f := range s.conn.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	for _, h := range hosts {
		if conn.BeyondPrivateNetwork(h) {
			return h
		}
	}
	return ""
}
