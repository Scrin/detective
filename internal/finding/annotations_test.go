package finding_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
)

func TestAnnotations(t *testing.T) {
	var got []map[string]any
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		methods = append(methods, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"id":7,"message":"Annotation added"}`))
	}))
	defer srv.Close()
	ep, err := conn.New("grafana annotations", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	a := finding.NewAnnotator(ep, []string{"detective"}, "")
	t0 := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}}
	c := correlate.Candidate{
		ID: "x", Start: t0, Critical: true, Title: "disk </data> filling & soon full (+1 related)",
		Signals: []detect.Signal{
			{Detector: "saturation", Entity: host, Start: t0, Summary: "disk filling", Critical: true},
			{Detector: "deviation", Entity: host, Start: t0, Summary: "I/O busy"},
		},
		Changes:    []detect.Change{{At: t0.Add(-time.Hour), Detail: "backup started"}},
		Recurrence: []time.Time{t0.AddDate(0, 0, -1)},
	}
	id, err := a.Create(context.Background(), c, nil)
	if err != nil || id != 7 {
		t.Fatalf("create: %d, %v", id, err)
	}
	c.End = t0.Add(time.Hour)
	if err := a.Update(context.Background(), id, c, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "POST /api/annotations,PATCH /api/annotations/7,DELETE /api/annotations/7" {
		t.Errorf("requests = %v", methods)
	}
	if text := got[0]["text"]; text != "disk &lt;/data&gt; filling &amp; soon full (+1 related)" {
		t.Errorf("text = %q", text)
	}
	tags, _ := json.Marshal(got[0]["tags"])
	if string(tags) != `["detective","candidate","entity:host=web1","severity:critical"]` {
		t.Errorf("tags = %s", tags)
	}
	if got[0]["timeEnd"] != nil || got[1]["timeEnd"] != float64(c.End.UnixMilli()) {
		t.Errorf("timeEnd: open %v, closed %v", got[0]["timeEnd"], got[1]["timeEnd"])
	}
}

func TestAnnotationText(t *testing.T) {
	c := correlate.Candidate{ID: "web@1", Title: "nginx p95 above its usual level"}
	f := &finding.Finding{ID: c.ID, Verdict: agent.Verdict{
		Title: `Matrix <img src=x onerror="alert(1)"> media errors & retries`, Summary: "A long summary.",
		Causes: []agent.Cause{{Text: "Visit https://example.com/fix"}},
	}}
	linked := finding.NewAnnotator(nil, nil, "https://detective.example.com/")
	for _, tc := range []struct {
		name string
		a    *finding.Annotator
		f    *finding.Finding
		want string
	}{
		{"candidate, no web UI", finding.NewAnnotator(nil, nil, ""), nil, "nginx p95 above its usual level"},
		{"candidate", linked, nil, `nginx p95 above its usual level<br><a href="https://detective.example.com/candidates/` + c.Short() +
			`" target="_blank">Open in Detective</a>`},
		// The LLM's title is text, escaped; nothing else from the finding is shown or linked.
		{"finding", linked, f, `Matrix &lt;img src=x onerror=&#34;alert(1)&#34;&gt; media errors &amp; retries<br>` +
			`<a href="https://detective.example.com/findings/` + f.Short() + `" target="_blank">Open in Detective</a>`},
	} {
		if got := tc.a.Text(c, tc.f); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	if long := finding.NewAnnotator(nil, nil, "").Text(correlate.Candidate{Title: strings.Repeat("é", 400)}, nil); len(long) > 304 {
		t.Errorf("a long title isn't cut: %d bytes", len(long))
	}
}
