package check

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
)

// apiProbe is a request that only the expected API answers correctly.
type apiProbe struct {
	// api names the expected API in messages, such as "the Loki API".
	api   string
	path  string
	query url.Values
	// parse validates a 2xx body and describes it.
	parse func(body []byte) (string, error)
	// pathHint suggests a fix when something else answers at the path.
	pathHint func(base *url.URL) string
	// method and body make the request something other than a GET without a body.
	method, contentType string
	body                []byte
}

// httpSteps sends the probe request through ep's client, which carries auth and TLS, and classifies the outcome
// into the client-cert, auth and api steps.
func httpSteps(ctx context.Context, res *report.Section, ep *conn.Endpoint, p apiProbe, cc *clientCert) ([]byte, bool) {
	method := cmp.Or(p.method, http.MethodGet)
	var body io.Reader
	if p.body != nil {
		body = bytes.NewReader(p.body)
	}
	resp, err := ep.Do(ctx, method, p.path, p.query, body, p.contentType)
	if err != nil {
		if step, detail, hint, ok := classifyCertAlert(err, cc); ok {
			res.Replace(report.Item{Name: step, Status: report.Fail, Detail: detail, Hint: hint})
			return nil, false
		}
		it := report.Item{Name: stepAPI, Status: report.Fail, Detail: requestError(err)}
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			it.Hint = "no answer within the timeout; a proxy in front may be slow, or the request may be blocked"
		}
		res.Add(it)
		return nil, false
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, conn.MaxResponseBytes))
	return answered(res, ep, p, resp, respBody, cc)
}

// answered classifies a response into the auth and api steps.
func answered(res *report.Section, ep *conn.Endpoint, p apiProbe, resp *http.Response, body []byte, cc *clientCert) ([]byte, bool) {
	msg := conn.Message(body)
	authDesc := describeAuth(&ep.HTTPConfig)

	switch code := resp.StatusCode; {
	case code == 495 || code == 496 || code == http.StatusBadRequest && strings.Contains(string(body), "SSL certificate"):
		res.Replace(nginxCertItem(string(body), cc))
		return nil, false
	case code == http.StatusUnauthorized:
		res.Add(unauthorizedItem(resp.Header.Get("WWW-Authenticate"), authDesc, msg))
		return nil, false
	case code == http.StatusForbidden:
		it := report.Item{Name: stepAuth, Status: report.Fail, Detail: "authenticated, but access is denied (403)"}
		if msg != "" {
			it.Detail += ": " + msg
		}
		if ep.Via != "" {
			it.Hint = "the Grafana credential may not query this datasource"
		}
		res.Add(it)
		return nil, false
	case code >= 300 && code < 400:
		res.Add(report.Item{Name: stepAuth, Status: report.OK, Detail: authDesc})
		res.Add(report.Item{
			Name: stepAPI, Status: report.Fail, Detail: fmt.Sprintf("redirected (%d) to %s", code, resp.Header.Get("Location")),
			Hint: "use the URL it redirects to, or set follow_redirects: true in http_config",
		})
		return nil, false
	case code == http.StatusNotFound:
		res.Add(report.Item{Name: stepAuth, Status: report.OK, Detail: authDesc})
		it := report.Item{Name: stepAPI, Status: report.Fail, Detail: fmt.Sprintf("nothing at %s (404)", ep.URL(p.path, nil).Redacted())}
		if msg != "" {
			it.Detail += ": " + msg
		}
		if ep.Via == "" && p.pathHint != nil {
			it.Hint = p.pathHint(ep.Base)
		} else if ep.Via != "" {
			it.Hint = "check the datasource UID, and that it belongs to the configured org"
		}
		res.Add(it)
		return nil, false
	case code == http.StatusTooManyRequests:
		res.Add(report.Item{Name: stepAuth, Status: report.OK, Detail: authDesc})
		res.Add(report.Item{Name: stepAPI, Status: report.Warn, Detail: "rate limited (429): " + msg})
		return nil, false
	case code >= 500:
		res.Add(report.Item{Name: stepAuth, Status: report.Info, Detail: authDesc + " (not verified: the server failed first)"})
		it := report.Item{Name: stepAPI, Status: report.Fail, Detail: fmt.Sprintf("server error %d %s", code, http.StatusText(code))}
		if msg != "" {
			it.Detail += ": " + msg
		}
		if code == http.StatusBadGateway || code == http.StatusGatewayTimeout {
			it.Hint = "a proxy in front of the backend couldn't reach it, or it took too long"
			if ep.Via != "" {
				it.Hint = "Grafana couldn't reach the backend behind this datasource, or it took too long"
			}
		}
		res.Add(it)
		return nil, false
	case code < 200 || code >= 300:
		res.Add(report.Item{Name: stepAuth, Status: report.OK, Detail: authDesc})
		res.Add(report.Item{Name: stepAPI, Status: report.Fail, Detail: fmt.Sprintf("%d %s: %s", code, http.StatusText(code), msg)})
		return nil, false
	}

	res.Add(report.Item{Name: stepAuth, Status: report.OK, Detail: authDesc})
	detail, err := p.parse(body)
	if err != nil {
		it := report.Item{Name: stepAPI, Status: report.Fail, Detail: fmt.Sprintf("something answered at %s, but not %s", ep.URL(p.path, nil).Redacted(), p.api)}
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			it.Detail += " (" + ct + ")"
		}
		if ep.Via == "" && p.pathHint != nil {
			it.Hint = p.pathHint(ep.Base)
		}
		res.Add(it)
		return nil, false
	}
	res.Add(report.Item{Name: stepAPI, Status: report.OK, Detail: detail})
	return body, true
}

// nginxCertItem interprets the 400 pages nginx serves when ssl_verify_client fails.
func nginxCertItem(body string, cc *clientCert) report.Item {
	switch {
	case strings.Contains(body, "No required SSL certificate was sent"):
		return report.Item{Name: stepClientCert, Status: report.Fail, Detail: "the server requires a client certificate and none was sent", Hint: missingCertHint(cc)}
	case strings.Contains(body, "certificate has expired"):
		return report.Item{Name: stepClientCert, Status: report.Fail, Detail: "the server rejected the client certificate: it has expired"}
	default:
		return report.Item{
			Name: stepClientCert, Status: report.Fail, Detail: "the server rejected the client certificate",
			Hint: "check that it's signed by the CA the server trusts, and hasn't expired or been revoked",
		}
	}
}

func unauthorizedItem(challenge, authDesc, msg string) report.Item {
	scheme := strings.ToLower(strings.SplitN(strings.TrimSpace(challenge), " ", 2)[0])
	it := report.Item{Name: stepAuth, Status: report.Fail}
	if authDesc == "no credentials" {
		it.Detail = "the server requires authentication"
		if challenge != "" {
			it.Detail += " (" + challenge + ")"
		}
		switch scheme {
		case "basic":
			it.Hint = "set basic_auth in http_config"
		case "bearer":
			it.Hint = "set authorization in http_config"
		default:
			it.Hint = "set basic_auth or authorization in http_config"
		}
		return it
	}
	it.Detail = "credentials rejected (401) for " + authDesc
	if msg != "" {
		it.Detail += ": " + msg
	}
	switch {
	case strings.Contains(strings.ToLower(msg), "organization"):
		it.Hint = "service-account tokens belong to one org: set org_id to the token's org, or create the token in the configured one"
	case scheme == "basic" && !strings.HasPrefix(authDesc, "Basic"):
		it.Hint = "the server asks for Basic auth (" + challenge + ")"
	case scheme == "bearer" && strings.HasPrefix(authDesc, "Basic"):
		it.Hint = "the server asks for a Bearer token"
	default:
		it.Hint = "check the credentials, and that the files they're read from hold the current values"
	}
	return it
}

// describeAuth summarises the credentials an http_config sends, without revealing them.
func describeAuth(hc *pconfig.HTTPClientConfig) string {
	var parts []string
	switch {
	case hc.BasicAuth != nil:
		if hc.BasicAuth.Username != "" {
			parts = append(parts, "Basic auth as "+hc.BasicAuth.Username)
		} else {
			parts = append(parts, "Basic auth")
		}
	case hc.Authorization != nil:
		parts = append(parts, hc.Authorization.Type+" credentials")
	case hc.OAuth2 != nil:
		parts = append(parts, "OAuth2 client credentials")
	}
	if hc.TLSConfig.CertFile != "" || hc.TLSConfig.Cert != "" {
		parts = append(parts, "client certificate")
	}
	if hc.HTTPHeaders != nil && len(hc.HTTPHeaders.Headers) > 0 {
		names := make([]string, 0, len(hc.HTTPHeaders.Headers))
		for n := range hc.HTTPHeaders.Headers {
			names = append(names, n)
		}
		parts = append(parts, "headers "+strings.Join(names, ", "))
	}
	if len(parts) == 0 {
		return "no credentials"
	}
	return strings.Join(parts, " + ")
}

// requestError shortens a client error to its cause.
func requestError(err error) string {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	return unwrapOp(err).Error()
}
