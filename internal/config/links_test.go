package config_test

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// unchecked are the hosts TestExternalLinks leaves alone: placeholders and this machine, and sites that refuse
// automated requests whatever the link, such as LinkedIn with its status 999.
var unchecked = []string{"example.com", "localhost", "127.0.0.1", "linkedin.com"}

// TestExternalLinks fails when a link to another site in the repository's markdown no longer answers: a status of
// 400 or more after redirects, or no answer, twice. It goes over the network, so it runs only with
// DETECTIVE_TEST_EXTERNAL_LINKS set, as the weekly Links workflow runs it: a link that rots fails that run, not every
// commit's. TestDocsLinks checks the links within the repository.
func TestExternalLinks(t *testing.T) {
	if os.Getenv("DETECTIVE_TEST_EXTERNAL_LINKS") == "" {
		t.Skip("set DETECTIVE_TEST_EXTERNAL_LINKS to check the links to other sites")
	}
	const root = "../.."
	// Each link, without its fragment, which never reaches the server, and the files it's in.
	links := map[string][]string{}
	for _, file := range markdownFiles(t, root) {
		rel, _ := filepath.Rel(root, file)
		for _, line := range proseLines(t, file) {
			for _, m := range mdLinkRE.FindAllStringSubmatch(mdCodeRE.ReplaceAllString(line, ""), -1) {
				u, err := url.Parse(m[1])
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || slices.ContainsFunc(unchecked, func(h string) bool {
					return u.Hostname() == h || strings.HasSuffix(u.Hostname(), "."+h)
				}) {
					continue
				}
				u.Fragment = ""
				if !slices.Contains(links[u.String()], rel) {
					links[u.String()] = append(links[u.String()], rel)
				}
			}
		}
	}
	if len(links) < 20 {
		t.Errorf("found %d links to other sites: the walk missed the docs", len(links))
	}
	client := &http.Client{Timeout: 30 * time.Second}
	// get answers a link's status, or 0 and the error.
	get := func(link string) (int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, http.NoBody)
		if err != nil {
			return 0, err
		}
		// Some sites answer a client that doesn't look like a browser with a 403.
		req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; detective-links; +https://github.com/Scrin/detective)")
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4) // a few at a time, so no site gets a burst
	for link, files := range links {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			status, err := get(link)
			if err != nil || status >= 400 {
				// Once more, a little later: a site that was briefly down or busy isn't a broken link.
				time.Sleep(5 * time.Second)
				status, err = get(link)
			}
			switch {
			case err != nil:
				t.Errorf("%s: %s doesn't answer: %v", strings.Join(files, ", "), link, err)
			case status >= 400:
				t.Errorf("%s: %s answers %d %s", strings.Join(files, ", "), link, status, http.StatusText(status))
			}
		})
	}
	wg.Wait()
}
