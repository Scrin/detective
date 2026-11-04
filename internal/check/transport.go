package check

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
)

// Step names, in the order they run.
const (
	stepConfig     = "config"
	stepNetwork    = "network"
	stepDNS        = "dns"
	stepTCP        = "tcp"
	stepTLS        = "tls"
	stepClientCert = "client-cert"
	stepAuth       = "auth"
	stepAPI        = "api"
	stepProxy      = "proxy"
)

// certExpiryWarning is how close to expiry a certificate gets a warning.
const certExpiryWarning = 14 * 24 * time.Hour

// clientCert records what happened to the client certificate during the handshake.
type clientCert struct {
	configured    bool
	requested     bool
	leaf          *x509.Certificate
	acceptableCAs [][]byte
}

// transport checks DNS, TCP and TLS separately, so a failure names its step. ok is false when HTTP can't work.
func transport(ctx context.Context, ep *conn.Endpoint, now time.Time) (steps []report.Item, cc *clientCert, ok bool) {
	hc := &ep.HTTPConfig
	cc = &clientCert{configured: hc.TLSConfig.CertFile != "" || hc.TLSConfig.Cert != "" || hc.TLSConfig.CertRef != ""}
	if hc.ProxyURL.URL != nil || hc.ProxyFromEnvironment {
		return []report.Item{{Name: stepNetwork, Status: report.Skip, Detail: "through an HTTP proxy; DNS, TCP and TLS are checked as part of the request"}}, cc, true
	}

	host := ep.Base.Hostname()
	port := ep.Base.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[ep.Base.Scheme]
	}

	var addrs []string
	if ip := net.ParseIP(host); ip != nil {
		addrs = []string{host}
	} else {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return append(steps, report.Item{
				Name: stepDNS, Status: report.Fail, Detail: fmt.Sprintf("can't resolve %s: %v", host, unwrapDNS(err)),
				Hint: "check the hostname in the URL, and that this host can resolve it",
			}), cc, false
		}
		for _, ip := range ips {
			addrs = append(addrs, ip.IP.String())
		}
		steps = append(steps, report.Item{Name: stepDNS, Status: report.OK, Detail: host + " → " + strings.Join(addrs, ", ")})
	}

	var (
		raw     net.Conn
		dialErr error
		addr    string
	)
	d := net.Dialer{Timeout: 10 * time.Second}
	start := time.Now()
	for _, a := range addrs {
		addr = net.JoinHostPort(a, port)
		raw, dialErr = d.DialContext(ctx, "tcp", addr)
		if dialErr == nil {
			break
		}
	}
	if dialErr != nil {
		return append(steps, report.Item{
			Name: stepTCP, Status: report.Fail, Detail: fmt.Sprintf("can't connect to port %s: %v", port, unwrapOp(dialErr)),
			Hint: "check the port in the URL, and any firewall between this host and the server",
		}), cc, false
	}
	defer raw.Close()
	steps = append(steps, report.Item{Name: stepTCP, Status: report.OK, Detail: fmt.Sprintf("%s in %s", addr, time.Since(start).Round(time.Millisecond))})

	if ep.Base.Scheme != "https" {
		return steps, cc, true
	}

	tlsCfg, err := pconfig.NewTLSConfig(&hc.TLSConfig)
	if err != nil {
		if isClientCertConfigError(err) {
			return append(steps, report.Item{Name: stepClientCert, Status: report.Fail, Detail: err.Error(), Hint: "check tls_config.cert_file and key_file: both readable, PEM, and a matching pair"}), cc, false
		}
		return append(steps, report.Item{Name: stepTLS, Status: report.Fail, Detail: err.Error()}), cc, false
	}
	if tlsCfg.ServerName == "" {
		tlsCfg.ServerName = host
	}
	tlsCfg.NextProtos = []string{"http/1.1"}
	getCert := tlsCfg.GetClientCertificate
	tlsCfg.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		cc.requested = true
		cc.acceptableCAs = cri.AcceptableCAs
		if getCert == nil {
			return &tls.Certificate{}, nil
		}
		c, err := getCert(cri)
		if c != nil && len(c.Certificate) > 0 {
			cc.leaf, _ = x509.ParseCertificate(c.Certificate[0])
		}
		return c, err
	}

	tc := tls.Client(raw, tlsCfg)
	hsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := tc.HandshakeContext(hsCtx); err != nil {
		step, detail, hint := classifyTLSError(err, cc)
		return append(steps, report.Item{Name: step, Status: report.Fail, Detail: detail, Hint: hint}), cc, false
	}
	steps = append(steps, serverCertItem(tc.ConnectionState(), hc.TLSConfig.InsecureSkipVerify, now))
	if item, ok := clientCertItem(cc, now); ok {
		steps = append(steps, item)
	}
	return steps, cc, true
}

func serverCertItem(cs tls.ConnectionState, insecure bool, now time.Time) report.Item {
	it := report.Item{Name: stepTLS, Status: report.OK}
	if len(cs.PeerCertificates) == 0 {
		it.Detail = tls.VersionName(cs.Version)
		return it
	}
	leaf := cs.PeerCertificates[0]
	it.Detail = fmt.Sprintf("%s; certificate for %s from %s, %s", tls.VersionName(cs.Version), certName(leaf), issuerName(leaf), validity(leaf, now))
	if leaf.NotAfter.Sub(now) < certExpiryWarning {
		it.Status = report.Warn
	}
	if insecure {
		it.Status = report.Warn
		it.Hint = "insecure_skip_verify is on: the server's identity isn't verified"
	}
	return it
}

func clientCertItem(cc *clientCert, now time.Time) (report.Item, bool) {
	switch {
	case cc.configured && cc.requested:
		it := report.Item{Name: stepClientCert, Status: report.OK, Detail: "requested by the server"}
		if cc.leaf != nil {
			it.Detail = fmt.Sprintf("sent %s from %s, %s", certName(cc.leaf), issuerName(cc.leaf), validity(cc.leaf, now))
			if cc.leaf.NotAfter.Sub(now) < certExpiryWarning {
				it.Status = report.Warn
			}
			if len(cc.acceptableCAs) > 0 && !acceptableIssuer(cc.leaf, cc.acceptableCAs) {
				it.Status = report.Warn
				it.Hint = "the server asks for certificates from other CAs than the one that issued this certificate"
			}
		}
		return it, true
	case cc.configured:
		return report.Item{Name: stepClientCert, Status: report.Warn, Detail: "configured, but the server didn't ask for one during the handshake"}, true
	case cc.requested:
		return report.Item{Name: stepClientCert, Status: report.Info, Detail: "the server asks for a client certificate; none is configured"}, true
	}
	return report.Item{}, false
}

func acceptableIssuer(leaf *x509.Certificate, cas [][]byte) bool {
	for _, ca := range cas {
		if bytes.Equal(ca, leaf.RawIssuer) {
			return true
		}
	}
	return false
}

// classifyTLSError names the step a handshake error belongs to.
func classifyTLSError(err error, cc *clientCert) (step, detail, hint string) {
	var (
		verr *tls.CertificateVerificationError
		rerr tls.RecordHeaderError
	)
	switch {
	case errors.As(err, &verr):
		var (
			unknown  x509.UnknownAuthorityError
			hostname x509.HostnameError
			invalid  x509.CertificateInvalidError
		)
		switch {
		case errors.As(verr.Err, &unknown):
			issuer := "an unknown CA"
			if len(verr.UnverifiedCertificates) > 0 {
				issuer = issuerName(verr.UnverifiedCertificates[0])
			}
			return stepTLS, "the server's certificate is signed by " + issuer + ", which isn't trusted", "set tls_config.ca_file to the CA that signs the server's certificate"
		case errors.As(verr.Err, &hostname):
			return stepTLS, verr.Err.Error(), "use the hostname the certificate is for, or set tls_config.server_name"
		case errors.As(verr.Err, &invalid) && invalid.Reason == x509.Expired:
			return stepTLS, "the server's certificate has expired: " + invalid.Detail, ""
		}
		return stepTLS, verr.Error(), ""
	case errors.As(err, &rerr):
		return stepTLS, "the server didn't answer with TLS", "if the server speaks plain HTTP on this port, use an http:// URL"
	}
	if s, d, h, ok := classifyCertAlert(err, cc); ok {
		return s, d, h
	}
	return stepTLS, unwrapOp(err).Error(), ""
}

// classifyCertAlert recognises TLS alerts a server sends when it rejects or misses a client certificate.
// With TLS 1.3 these arrive after the handshake, on the first read, so they also show up as HTTP errors.
func classifyCertAlert(err error, cc *clientCert) (step, detail, hint string, ok bool) {
	msg := err.Error()
	if !strings.Contains(msg, "remote error: tls:") {
		return "", "", "", false
	}
	alert := msg[strings.LastIndex(msg, "remote error: tls:")+len("remote error: tls:"):]
	alert = strings.TrimSpace(alert)
	switch alert {
	case "certificate required":
		return stepClientCert, "the server requires a client certificate and none was sent", missingCertHint(cc), true
	case "bad certificate", "unknown certificate authority", "certificate expired", "certificate revoked",
		"unsupported certificate", "certificate unknown", "access denied":
		if !cc.configured {
			return stepClientCert, "the server requires a client certificate (" + alert + ")", missingCertHint(cc), true
		}
		return stepClientCert, "the server rejected the client certificate: " + alert, "check that the certificate is signed by the CA the server trusts and hasn't expired", true
	case "handshake failure":
		if cc.requested && !cc.configured {
			return stepClientCert, "handshake failure after the server asked for a client certificate", missingCertHint(cc), true
		}
	}
	return "", "", "", false
}

func missingCertHint(cc *clientCert) string {
	if cc.configured {
		return "a certificate is configured but wasn't sent; check that it's issued by a CA the server accepts"
	}
	return "set tls_config.cert_file and key_file"
}

func isClientCertConfigError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "client cert") || strings.Contains(msg, "client key")
}

func certName(c *x509.Certificate) string {
	if len(c.DNSNames) > 0 {
		if len(c.DNSNames) > 1 {
			return fmt.Sprintf("%s (+%d)", c.DNSNames[0], len(c.DNSNames)-1)
		}
		return c.DNSNames[0]
	}
	if c.Subject.CommonName != "" {
		return c.Subject.CommonName
	}
	return c.Subject.String()
}

func issuerName(c *x509.Certificate) string {
	switch {
	case c.Issuer.CommonName != "" && len(c.Issuer.Organization) > 0 && !strings.Contains(c.Issuer.CommonName, c.Issuer.Organization[0]):
		return c.Issuer.Organization[0] + " " + c.Issuer.CommonName
	case c.Issuer.CommonName != "":
		return c.Issuer.CommonName
	}
	return c.Issuer.String()
}

func validity(c *x509.Certificate, now time.Time) string {
	left := c.NotAfter.Sub(now)
	if left < 0 {
		return "expired " + c.NotAfter.UTC().Format(time.DateOnly)
	}
	return fmt.Sprintf("valid until %s (%d days)", c.NotAfter.UTC().Format(time.DateOnly), int(left.Hours()/24))
}

func unwrapDNS(err error) error {
	if de, ok := errors.AsType[*net.DNSError](err); ok {
		if de.IsNotFound {
			return errors.New("no such host")
		}
		return errors.New(de.Err)
	}
	return err
}

// unwrapOp drops the "dial tcp 1.2.3.4:443:" prefix from network errors, which the report already shows.
func unwrapOp(err error) error {
	if oe, ok := errors.AsType[*net.OpError](err); ok && oe.Err != nil {
		return oe.Err
	}
	return err
}
