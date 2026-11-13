package agent_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
)

// journal holds a stream's lines and records the selectors it was asked for. A selector it has no lines for, such as
// another scope's, gets none.
type journal struct {
	match string
	lines []query.LogLine
	asked []string
}

func (j *journal) Lines(_ context.Context, sel string, start, end time.Time, limit int) ([]query.LogLine, bool, error) {
	j.asked = append(j.asked, sel)
	if !strings.Contains(sel, j.match) {
		return nil, false, nil
	}
	filter := ""
	if _, f, ok := strings.Cut(sel, ` |= "`); ok {
		filter = strings.TrimSuffix(f, `"`)
	}
	var out []query.LogLine
	for _, l := range j.lines {
		if !l.T.Before(start) && l.T.Before(end) && strings.Contains(l.Line, filter) && len(out) < limit {
			out = append(out, l)
		}
	}
	return out, false, nil
}

func logItems(t *testing.T, j *journal, now time.Time, ss ...detect.Signal) map[string][]string {
	t.Helper()
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	scopes := []config.Scope{
		{Name: "system", Logs: `{syslog_identifier=~"kernel|systemd.*"}`},
		{Name: "chat", Logs: `{compose_project="chat", level!="INFO"}`},
	}
	b := &agent.Builder{Redact: red, Location: time.UTC, Lines: j, Scopes: scopes}
	c := correlate.Candidate{ID: "c", Start: ss[0].Start, Signals: ss}
	items := map[string][]string{}
	for _, it := range b.Build(t.Context(), c, nil, now).Items {
		if it.Kind == "context" || it.Kind == "fields" {
			items[it.Kind] = append(items[it.Kind], it.Text)
		}
	}
	return items
}

// TestLogContext checks that an error's context shows the request it belongs to being answered, read through the
// scope that holds the stream.
func TestLogContext(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 17, 55, 43, 0, time.UTC)
	line := func(ms int, text string) query.LogLine {
		return query.LogLine{T: t0.Add(time.Duration(ms) * time.Millisecond), Line: text}
	}
	errLine := `level=error msg="address 2001:db8::1: too many colons in address"`
	j := &journal{match: `level!="INFO", container_name="media"`, lines: []query.LogLine{
		line(-900, `level=info msg="Replying with result" requestId=REQ-1`),
		line(177, errLine),
		line(178, `level=warning msg="Access token cache is disabled for this host" requestId=REQ-2`),
		line(213, `level=info msg="Replying with result: DownloadResponse" requestId=REQ-2`),
	}}
	s := detect.Signal{
		ID: "template/rate/7/host=chat1/compose_project=chat/container_name=media", Detector: "template", Name: "rate/7",
		Source: inventory.SourceLoki, Start: t0.Add(177 * time.Millisecond), Summary: "error message far above its usual rate",
		Entity: inventory.Entity{
			Scope: inventory.Ref{Label: "host", Value: "chat1"}, Group: inventory.Ref{Label: "compose_project", Value: "chat"},
			Workload: inventory.Ref{Label: "container_name", Value: "media"},
		},
		Examples: []string{errLine},
	}
	// A signature on the same lines adds no second copy of the context.
	signature := s
	signature.ID, signature.Detector, signature.Name = "signature/bad_address/host=chat1", "signature", "bad_address"
	items := logItems(t, j, t0.Add(3*time.Minute), s, signature)
	if len(items["context"]) != 1 {
		t.Fatalf("%d context items, want 1", len(items["context"]))
	}
	want := `in the same stream, the signal's first line marked >
  17:55:42.100 level=info msg="Replying with result" requestId=REQ-1
> 17:55:43.177 level=error msg="address 2001:db8::1: too many colons in address"
  17:55:43.178 level=warning msg="Access token cache is disabled for this host" requestId=REQ-2
  17:55:43.213 level=info msg="Replying with result: DownloadResponse" requestId=REQ-2`
	if items["context"][0] != want {
		t.Errorf("context:\n%s\nwant\n%s", items["context"][0], want)
	}
	// Read through the scopes: the system scope finds nothing for the stream, the chat scope does.
	if len(j.asked) < 2 || !strings.Contains(j.asked[0], `syslog_identifier=~"kernel|systemd.*"`) ||
		!strings.Contains(j.asked[1], `{compose_project="chat", level!="INFO", container_name="media", host="chat1"}`) {
		t.Errorf("asked %q", j.asked)
	}
}

// TestLogFields checks that the field counts show one name behind most of a resolver's failures.
func TestLogFields(t *testing.T) {
	t0 := time.Date(2026, 11, 7, 22, 19, 0, 0, time.UTC)
	var lines []query.LogLine
	for i := range 12 {
		q := "_matrix._tcp.dead.example.org. IN SRV"
		if i%4 == 3 {
			q = fmt.Sprintf("host%d.example.com. IN AAAA", i)
		}
		lines = append(lines, query.LogLine{
			T: t0.Add(-time.Duration(12-i) * time.Minute),
			Line: fmt.Sprintf(`time="t%d" level=error msg="[resolver] failed to query external DNS server" dns-server="udp:192.0.2.%d:53" question=%q spanID=%016x traceID=%032x`,
				i, 1+i%2, q, i, i/2),
		})
	}
	j := &journal{match: `syslog_identifier="dockerd"`, lines: lines}
	s := detect.Signal{
		ID: "template/rate/53/host=dns1/syslog_identifier=dockerd", Detector: "template", Name: "rate/53", Source: inventory.SourceLoki,
		Start: lines[11].T, Summary: "error message far above its usual rate",
		Entity: inventory.Entity{
			Scope: inventory.Ref{Label: "host", Value: "dns1"}, Workload: inventory.Ref{Label: "syslog_identifier", Value: "dockerd"},
		},
		Examples: []string{lines[11].Line},
	}
	items := logItems(t, j, t0.Add(time.Minute), s)
	want := `12 lines containing "failed to query external DNS server" from 22:03 to 22:20:
  question: 9× "_matrix._tcp.dead.example.org. IN SRV", 1× "host11.example.com. IN AAAA", 1× "host3.example.com. IN AAAA", and 1 more values
  dns-server: 6× "udp:192.0.2.1:53", 6× "udp:192.0.2.2:53"
  the same in every line: level="error"`
	// The time, unique span IDs and trace IDs shared by a few lines each are left out.
	if len(items["fields"]) != 1 || items["fields"][0] != want {
		t.Errorf("fields:\n%q\nwant\n%s", items["fields"], want)
	}
}
