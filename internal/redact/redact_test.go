package redact_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/redact"
)

func TestSecrets(t *testing.T) {
	var r *redact.Redactor // secrets are masked even without a configured redactor
	for _, tc := range []struct{ in, want string }{
		{`GET /api Authorization: Bearer abcdefghijklmnopqrstuvwxyz012345`, `GET /api Authorization: Bearer <redacted>`},
		{`curl -H "Authorization: Basic dXNlcjpwYXNzd29yZA=="`, `curl -H "Authorization: Basic <redacted>"`},
		{`token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U used`, `token <redacted> used`},
		{`dial https://admin:hunter2@db.example.com:5432/app failed`, `dial https://<redacted>@db.example.com:5432/app failed`},
		{`level=error msg="login failed" password=hunter2 user=bob`, `level=error msg="login failed" password=<redacted> user=bob`},
		{`{"client_secret": "s3cr3t-value", "id": 4}`, `{"client_secret": "<redacted>", "id": 4}`},
		{`key sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz012345 rejected`, `key <redacted> rejected`},
		{`push with ghp_0123456789abcdefghijABCDEFGHIJ0123456789 denied`, `push with <redacted> denied`},
		{`grafana glsa_0123456789abcdefABCDEF0123456789_0a1b2c3d expired`, `grafana <redacted> expired`},
		{`aws AKIAIOSFODNN7EXAMPLE used`, `aws <redacted> used`},
		{"-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIBkg\n-----END EC PRIVATE KEY-----", `<redacted>`},
		// Ordinary words stay.
		{`level=info msg="token refreshed" tokens=12`, `level=info msg="token refreshed" tokens=12`},
	} {
		if got := r.String(tc.in); got != tc.want {
			t.Errorf("String(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

func TestPersonalData(t *testing.T) {
	r, err := redact.New([]string{"ip", "email"}, map[string]string{"matrix_id": `@[a-z0-9._=/+-]+:[a-z0-9.-]+`})
	if err != nil {
		t.Fatal(err)
	}
	in := `2026-11-03 13:04:05,123 - synapse.push - WARNING - Failed to send badge count to @alice:example.com from 192.0.2.7:8448 ` +
		`and 2001:db8::1, again 192.0.2.7, mail bob@example.org; @bob:example.com at 10:30:00 mac aa:bb:cc:dd:ee:ff ` +
		`by user-runtime-dir@1000.service`
	got := r.String(in)
	for _, gone := range []string{"alice", "@bob:", "192.0.2.7", "2001:db8::1", "bob@example.org"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q survived:\n%s", gone, got)
		}
	}
	for _, kept := range []string{"13:04:05,123", "10:30:00", "aa:bb:cc:dd:ee:ff", ":8448", "synapse.push", "user-runtime-dir@1000.service"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%q was masked:\n%s", kept, got)
		}
	}
	ips := regexp.MustCompile(`ip_[0-9a-f]{4}`).FindAllString(got, -1)
	if len(ips) != 3 || ips[0] != ips[2] || ips[0] == ips[1] {
		t.Errorf("ip placeholders %v: the same address must get the same one, and different ones different", ips)
	}
	ids := regexp.MustCompile(`matrix_id_[0-9a-f]{4}`).FindAllString(got, -1)
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Errorf("matrix id placeholders %v", ids)
	}
	if r.String(in) != got {
		t.Error("placeholders aren't stable")
	}
	other, _ := redact.New([]string{"ip"}, nil)
	if other.String("192.0.2.7") == r.String("192.0.2.7") {
		t.Error("two redactors share placeholders; each must have its own key")
	}
}
