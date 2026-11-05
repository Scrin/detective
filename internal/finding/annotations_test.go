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
	a := finding.NewAnnotator(ep, []string{"detective"}, time.UTC)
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
	text, _ := got[0]["text"].(string)
	for _, want := range []string{"disk /data filling  soon full", "Signals:", "- I/O busy (deviation, from 10:00)", "Changes before it:\n- 09:00 backup started", "on 1 of the last 7 days"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	tags, _ := json.Marshal(got[0]["tags"])
	if string(tags) != `["detective","candidate","entity:host=web1","severity:critical"]` {
		t.Errorf("tags = %s", tags)
	}
	if got[0]["timeEnd"] != nil || got[1]["timeEnd"] != float64(c.End.UnixMilli()) {
		t.Errorf("timeEnd: open %v, closed %v", got[0]["timeEnd"], got[1]["timeEnd"])
	}
}
