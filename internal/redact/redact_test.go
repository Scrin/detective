package redact_test

import (
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/config"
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
		// A key ending in a hyphen, with a word character right after it: \b holds there only in the whole line.
		{`maps AIzaAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA-x used`, `maps <redacted>x used`},
		{"-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIBkg\n-----END EC PRIVATE KEY-----", `<redacted>`},
		// Ordinary words stay.
		{`level=info msg="token refreshed" tokens=12`, `level=info msg="token refreshed" tokens=12`},
	} {
		if got := r.String(tc.in); got != tc.want {
			t.Errorf("String(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
		// Counting what's masked, as the runner does, masks the same.
		counting, _ := redact.New(nil, nil)
		n := 0
		counting.Counted = func(string) { n++ }
		if got := counting.String(tc.in); got != tc.want || n != strings.Count(tc.want, redact.Secret) {
			t.Errorf("counting: String(%q)\n got %q, %d counted\nwant %q", tc.in, got, n, tc.want)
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

// TestForConfig checks that redact's masks apply without any scope, and that a scope's masks add to them.
func TestForConfig(t *testing.T) {
	cfg := &config.Config{
		Redact: config.Redact{Mask: []string{"email"}, MaskPatterns: map[string]string{"ticket": `TCK-[0-9]+`}},
		Scopes: []config.Scope{{Name: "chat", Mask: []string{"ip"}, MaskPatterns: map[string]string{"user": `@[a-z]+:example\.com`}}},
	}
	r, err := redact.ForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := r.String("TCK-1234 from bob@example.org at 192.0.2.7 by @alice:example.com via https://example.com/x")
	for _, gone := range []string{"TCK-1234", "bob@example.org", "192.0.2.7", "@alice"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q survived: %s", gone, got)
		}
	}
	if !strings.Contains(got, "https://example.com/x") {
		t.Errorf("the URL was masked, but no mask names url: %s", got)
	}
	r, err = redact.ForConfig(&config.Config{Redact: config.Redact{Mask: []string{"ip"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.String("client 192.0.2.7"); strings.Contains(got, "192.0.2.7") {
		t.Errorf("redact's mask needs no scope: %s", got)
	}
}

// TestURLs checks that whole URLs are masked when url is on: plain, JSON-escaped and percent-encoded inside another
// URL's query, with the punctuation around them left, and an address inside a URL masked with it.
func TestURLs(t *testing.T) {
	r, err := redact.New([]string{"ip", "url"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ph := regexp.MustCompile(`url_[0-9a-f]{4}`)
	for _, tc := range []struct{ in, want string }{
		{`msg="Getting image from https://img.example.com/kf/S1.jpg"`, `msg="Getting image from URL"`},
		{`queryString="ts=1792855020000&url=https%3A%2F%2Fshop.example.com%2Fitem%2F42.html%3Fspm%3Da&width=14"`, `queryString="ts=1792855020000&url=URL&width=14"`},
		{`{"url":"https:\/\/shop.example.com\/item\/42"}`, `{"url":"URL"}`},
		{`see the docs (https://example.com/docs/a_(b)).`, `see the docs (URL).`},
		{`upstream: "http://192.0.2.10:18081/metrics", host: "f.example.com"`, `upstream: "URL", host: "f.example.com"`},
		// No scheme, no URL: request paths stay.
		{`request: "GET /api/v1/media/thumbnail/a HTTP/2.0", path=/api/datasources`, `request: "GET /api/v1/media/thumbnail/a HTTP/2.0", path=/api/datasources`},
	} {
		if got := ph.ReplaceAllString(r.String(tc.in), "URL"); got != tc.want {
			t.Errorf("String(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
	// The same link gets the same placeholder each time; another link another.
	a, b := r.String("https://shop.example.com/item/42"), r.String("https://shop.example.com/item/43")
	if a != r.String("https://shop.example.com/item/42") || a == b {
		t.Errorf("placeholders %q, %q", a, b)
	}
	// Without url, links stay.
	plain, _ := redact.New([]string{"ip"}, nil)
	if got := plain.String("https://shop.example.com/item/42"); got != "https://shop.example.com/item/42" {
		t.Errorf("without url: %q", got)
	}
}

// TestCounted counts each value masked by its mask, and masks the same with counting as without.
func TestCounted(t *testing.T) {
	in := "login as bob@example.org from 192.0.2.7, again from 192.0.2.7, ticket TCK-1234, Authorization: Bearer abcdefghijklmnopqrstuvwxyz012345"
	plain, _ := redact.New([]string{"ip", "email"}, map[string]string{"ticket": `TCK-[0-9]+`})
	r, _ := redact.New([]string{"ip", "email"}, map[string]string{"ticket": `TCK-[0-9]+`})
	counted := map[string]int{}
	r.Counted = func(mask string) { counted[mask]++ }
	got := r.String(in)
	if want := map[string]int{"secret": 1, "ip": 2, "email": 1, "ticket": 1}; !maps.Equal(counted, want) {
		t.Errorf("counted %v, want %v", counted, want)
	}
	// Placeholders differ between redactors, so compare with them masked out.
	ph := regexp.MustCompile(`(ip|email|ticket)_[0-9a-f]{4}`)
	if a, b := ph.ReplaceAllString(got, "X"), ph.ReplaceAllString(plain.String(in), "X"); a != b {
		t.Errorf("counting changed what's masked:\n%s\n%s", a, b)
	}
}

// TestForConfigMasksLabels: the configuration's mask_labels reach the redactor, each in its jobs or every job's.
func TestForConfigMasksLabels(t *testing.T) {
	r, err := redact.ForConfig(&config.Config{Redact: config.Redact{MaskLabels: []config.MaskLabel{
		{Label: "friendly_name", Jobs: []string{"home"}}, {Label: "name", Jobs: []string{"bridge"}}, {Label: "owner"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	got := r.String(`up{friendly_name="John's phone", job="home"} up{name="Sauna", job="bridge"} up{name="orders", owner="Anna", job="app"}`)
	if strings.Contains(got, "John") || strings.Contains(got, "Sauna") || strings.Contains(got, "Anna") || !strings.Contains(got, `name="orders"`) {
		t.Errorf("got %s: want the friendly name, the bridge's name and the owner masked, the app's name kept", got)
	}
}
