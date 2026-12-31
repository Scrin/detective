package agent_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// calls answers with a tool call first, then with whatever the rest of the replies say.
type calls struct {
	fake
	toolName, toolArgs string
}

func (c *calls) Chat(ctx context.Context, req llm.Request) (*llm.Response, error) {
	if c.toolName != "" && len(req.Tools) > 0 {
		c.reqs = append(c.reqs, req)
		name := c.toolName
		c.toolName = ""
		return &llm.Response{Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "c1", Type: "function", Function: llm.FunctionCall{Name: name, Arguments: c.toolArgs}},
		}}, FinishReason: "tool_calls"}}}, nil
	}
	return c.fake.Chat(ctx, req)
}

// series answers every range query with one series rising from 10 to 40.
type series struct{}

func (series) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	s := query.Series{Labels: map[string]string{"host": "web1"}}
	for t := start; !t.After(end); t = t.Add(step) {
		s.Points = append(s.Points, query.Point{T: t, V: 10 + 30*float64(t.Sub(start))/float64(end.Sub(start))})
	}
	return []query.Series{s}, nil
}

var now = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

func candidate(critical bool) correlate.Candidate {
	s := detect.Signal{ID: "disk", Detector: "saturation", Name: "node_disk_space", Start: now.Add(-time.Hour), Summary: "disk / on web1 is 91.2% full and rising", Critical: critical}
	return correlate.Candidate{ID: "c1", Fingerprint: "fp", Start: s.Start, Signals: []detect.Signal{s}, Title: s.Summary, Critical: critical}
}

func triager(t *testing.T, c agent.Chatter, features config.LLMFeatures) *agent.Triager {
	t.Helper()
	r, err := redact.New([]string{"ip"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := &agent.Tools{Sources: detect.Sources{Metrics: series{}}, Now: func() time.Time { return now }, Location: time.UTC}
	return agent.NewTriager(c, &config.LLM{Model: "m", Features: features, MaxToolRounds: 3}, tools, r, "web1 serves the shop.")
}

func TestTriageWithATool(t *testing.T) {
	answer := `{"verdict":"anomaly","severity":"critical","confidence":"high","title":"Disk on web1 filling",` +
		`"summary":"The root disk on web1 is 91.2% full. Usage rose from 10 to 40.","causes":[{"text":"Usage rose from 10 to 40 in three hours","evidence":["E1","E2"],"quotes":["91.2% full"]}],` +
		`"next_checks":["Look for large new files"]}`
	c := &calls{fake: fake{replies: []string{answer}}, toolName: "query_metrics", toolArgs: `{"query":"node_filesystem_avail_bytes","hours":3}`}
	tr := triager(t, c, config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema})
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{Candidate: "c1"}
	p.Add(r, "signal", "disk / on web1 is 91.2% full and rising", "disk / on web1 is 91.2% full and rising", false)
	cs, err := tr.Triage(context.Background(), candidate(false), p, config.SeverityWarning)
	if err != nil {
		t.Fatal(err)
	}
	if cs.ToolCalls != 1 || len(p.Items) != 2 || p.Items[1].Kind != "tool" || !strings.Contains(p.Items[1].Text, "min 10") {
		t.Fatalf("tool calls %d, pack %+v", cs.ToolCalls, p.Items)
	}
	v := cs.Verdict
	if v.Verdict != "anomaly" || len(v.Causes) != 1 || v.Severity != "warning" {
		t.Errorf("verdict = %+v, problems %v: want the cause kept and critical lowered to warning", v, cs.Problems)
	}
	if !strings.Contains(c.reqs[0].Messages[0].Content, "web1 serves the shop.") {
		t.Error("the system card isn't in the prompt")
	}
	last := cs.Transcript[len(cs.Transcript)-1]
	if last.Role != "assistant" || !strings.Contains(last.Content, "Disk on web1") {
		t.Errorf("transcript ends with %+v", last)
	}
}

// TestTriageAsksForTheVerdict checks that the model is told the verdict's form when it has tool rounds, and that an
// answer in prose after them is kept and turned into the verdict, rather than dropped and judged afresh.
func TestTriageAsksForTheVerdict(t *testing.T) {
	prose := "The disk on web1 fills because usage rose from 10 to 40: an anomaly."
	answer := `{"verdict":"anomaly","severity":"warning","confidence":"high","title":"Disk on web1 filling",` +
		`"summary":"The root disk on web1 is 91.2% full.","causes":[],"next_checks":[]}`
	c := &calls{fake: fake{replies: []string{prose, answer}}, toolName: "query_metrics", toolArgs: `{"query":"node_filesystem_avail_bytes","hours":3}`}
	tr := triager(t, c, config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema})
	o := &observed{}
	tr.Observer = o
	cs, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.reqs) != 3 || !slices.Equal(o.endings, []string{agent.EndingAsked}) || cs.Verdict.Verdict != "anomaly" {
		t.Fatalf("%d requests, endings %q, verdict %+v: want a tool round, the prose, and the verdict asked for", len(c.reqs), o.endings, cs.Verdict)
	}
	if system := c.reqs[0].Messages[0].Content; !strings.Contains(system, "answer with only your verdict") || !strings.Contains(system, `"next_checks"`) {
		t.Errorf("the system prompt doesn't give the verdict's form: %q", system)
	}
	last := c.reqs[2]
	n := len(last.Messages)
	if last.Messages[n-2].Role != "assistant" || last.Messages[n-2].Content != prose || last.Messages[n-1].Content != "Give that judgement as the verdict object." {
		t.Errorf("the last request must hold the prose and ask for it as the verdict: %+v", last.Messages[n-2:])
	}
	if last.ResponseFormat == nil || last.ResponseFormat.Type != "json_schema" || len(last.Tools) != 0 {
		t.Errorf("the last request has response format %+v and %d tools: want the schema and no tools", last.ResponseFormat, len(last.Tools))
	}

	// Without tool rounds, the one request asks for the verdict in its schema, and the prompt needn't describe it.
	f := &fake{replies: []string{answer}}
	r, _ := redact.New(nil, nil)
	tools := &agent.Tools{Sources: detect.Sources{Metrics: series{}}, Now: func() time.Time { return now }, Location: time.UTC}
	tr = agent.NewTriager(f, &config.LLM{Model: "m", Features: config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema}}, tools, r, "")
	if _, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if len(f.reqs) != 1 || strings.Contains(f.reqs[0].Messages[0].Content, "answer with only your verdict") {
		t.Errorf("%d requests, system prompt %q: want one, without the verdict's form", len(f.reqs), f.reqs[0].Messages[0].Content)
	}
}

func TestTriageRepairsAnAnswer(t *testing.T) {
	bad := `{"verdict":"broken","severity":"warning","confidence":"high","title":"x","summary":"One. Two. Three. Four.","causes":[],"next_checks":[]}`
	good := `{"verdict":"expected","severity":"warning","confidence":"medium","title":"Nightly backup","summary":"A backup fills the disk. It runs nightly. It ends by six. Nothing else.","causes":[],"next_checks":[]}`
	f := &fake{replies: []string{bad, good}}
	tr := triager(t, f, config.LLMFeatures{Tools: config.ToolsPrompt, ResponseFormat: config.ResponseFormatNone})
	cs, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning)
	if err != nil {
		t.Fatal(err)
	}
	if cs.Verdict.Verdict != "expected" || cs.Verdict.Severity != "info" || len(f.reqs) != 2 || cs.Verdict.Summary != "A backup fills the disk. It runs nightly. It ends by six." {
		t.Errorf("verdict %+v after %d requests, problems %v", cs.Verdict, len(f.reqs), cs.Problems)
	}
	said, answers := false, 0
	for _, m := range f.reqs[1].Messages {
		said = said || strings.Contains(m.Content, `verdict "broken"`)
		if m.Role == "assistant" {
			answers++
		}
	}
	if !said || answers != 1 {
		t.Errorf("the repair request must say what's wrong and hold the answer once: %+v", f.reqs[1].Messages)
	}
}

func TestVerify(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "signal", "log lines a second on api", "rose to 94.5/s from 2/s at 14:49", false)
	p.Add(r, "signal", "requests", `GET /login?next=/admin HTTP/1.1 from a crawler`, true)
	v := agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "t", Summary: "s", Causes: []agent.Cause{
		{Text: "volume rose to 94.5/s", Evidence: []string{"E1"}, Quotes: []string{"rose to 94.5/s"}},
		{Text: "volume rose to 95/s", Evidence: []string{"E1"}},
		{Text: "volume rose to 300/s", Evidence: []string{"E1"}},
		{Text: "x", Evidence: []string{"E9"}},
		{Text: "x", Evidence: []string{"E1"}, Quotes: []string{"rose to 99/s"}},
	}}
	kept, notes := agent.Verify(v, p, candidate(false), config.SeverityWarning)
	if len(kept.Causes) != 2 || len(notes) != 3 {
		t.Errorf("kept %+v, notes %v: want the first two causes, rounding allowed", kept.Causes, notes)
	}
	// Quotes may leave words out with an ellipsis and lose JSON escapes; one cited from the wrong item gains the
	// right one.
	p.Add(r, "logs", "errors", `msg="read udp4 ip_a72f:51744->ip_c4c8:53: i/o timeout" count=12`, false)
	v = agent.Verdict{Verdict: "anomaly", Severity: "warning", Causes: []agent.Cause{
		{Text: "DNS timeouts", Evidence: []string{"E3"}, Quotes: []string{`msg=\"read udp4 … i/o timeout\"`}},
		{Text: "DNS timeouts", Evidence: []string{"E1"}, Quotes: []string{"i/o timeout"}},
	}}
	kept, notes = agent.Verify(v, p, candidate(false), config.SeverityWarning)
	if len(kept.Causes) != 2 || !slices.Contains(kept.Causes[1].Evidence, "E3") {
		t.Errorf("kept %+v, notes %v", kept.Causes, notes)
	}
	// Evidence that outsiders write can't carry a notification on its own.
	v = agent.Verdict{Verdict: "anomaly", Severity: "warning", Causes: []agent.Cause{{Text: "a crawler", Evidence: []string{"E2"}}}}
	if kept, _ := agent.Verify(v, p, candidate(false), config.SeverityWarning); kept.Severity != "info" {
		t.Errorf("severity %s, want info", kept.Severity)
	}
	// Critical stands when the candidate carries deterministic evidence for it.
	v = agent.Verdict{Verdict: "anomaly", Severity: "critical", Causes: []agent.Cause{{Text: "x", Evidence: []string{"E1"}}}}
	if kept, _ := agent.Verify(v, p, candidate(true), config.SeverityWarning); kept.Severity != "critical" {
		t.Errorf("severity %s, want critical", kept.Severity)
	}
}

// TestVerifyCitationsWithWords: a citation that says what the item is after its ID cites the item, and only the ID is
// kept. What it says isn't evidence, and an item that doesn't exist is still none.
func TestVerifyCitationsWithWords(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "signal", "requests a second on api", "rose to 94.5/s from 2/s at 14:49", false)
	p.Add(r, "logs", "requests", "GET /login?next=/admin HTTP/1.1 from a crawler", true)
	for _, tc := range []struct {
		cites, want []string // want is nil when the cause is dropped
		quote       string
	}{
		{[]string{"E1 (requests by host, my query)"}, []string{"E1"}, "rose to 94.5/s"},
		{[]string{`E1: "rose to 94.5/s from 2/s"`}, []string{"E1"}, ""},
		{[]string{"E1 [signal]", "E1", " E2 "}, []string{"E1", "E2"}, ""},
		{[]string{"[E1]"}, []string{"E1"}, ""},
		{[]string{"E1 (the pool is exhausted)"}, nil, "the pool is exhausted"}, // only the citation says so
		{[]string{"E9 (requests by host)"}, nil, ""},
		{[]string{"E12"}, nil, ""},
		{[]string{"E1x"}, nil, ""},
		{[]string{"the requests in E1"}, nil, ""},
	} {
		c := agent.Cause{Text: "traffic rose", Evidence: slices.Clone(tc.cites)}
		if tc.quote != "" {
			c.Quotes = []string{tc.quote}
		}
		kept, notes := agent.Verify(agent.Verdict{Verdict: "anomaly", Severity: "warning", Causes: []agent.Cause{c}}, p, candidate(false), config.SeverityWarning)
		if tc.want == nil {
			if len(kept.Causes) != 0 {
				t.Errorf("%q: kept %+v", tc.cites, kept.Causes)
			}
			continue
		}
		if len(kept.Causes) != 1 || !slices.Equal(kept.Causes[0].Evidence, tc.want) {
			t.Errorf("%q: kept %+v, notes %q, want evidence %q", tc.cites, kept.Causes, notes, tc.want)
		}
		if !slices.Equal(c.Evidence, tc.cites) {
			t.Errorf("%q: the model's own answer became %q", tc.cites, c.Evidence)
		}
	}
	// Words after the ID don't hide that outsiders wrote the item.
	v := agent.Verdict{Verdict: "anomaly", Severity: "warning", Causes: []agent.Cause{{Text: "a crawler", Evidence: []string{"E2 (E1 agrees)"}}}}
	if kept, _ := agent.Verify(v, p, candidate(false), config.SeverityWarning); len(kept.Causes) != 1 || kept.Severity != "info" {
		t.Errorf("kept %+v at %s, want one cause at info", kept.Causes, kept.Severity)
	}
}

// TestVerifyWrappedQuotes keeps quotes the model wrapped in quotation marks, whether or not the evidence has quotation
// marks around the same words, as a triage did with a DNS error; a quote it reworded is still dropped.
// TestVerifyFaultFloor raises an anomaly below warning to warning when the candidate has a signature hit that's a
// failure in itself, such as the OOM killer ending a process, and leaves other verdicts, other signatures and
// evidence outsiders wrote as they were.
func TestVerifyFaultFloor(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "signal", "the OOM killer ended a process", "Memory cgroup out of memory: Killed process 977941 (python)", false)
	p.Add(r, "logs", "requests", "GET /?q=Out+of+memory:+Killed+process+1 from a crawler", true)
	oom := candidate(false)
	oom.Signals = append(oom.Signals, detect.Signal{ID: "oom", Detector: detect.DetectorSignature, Name: "oom_kill", Start: now})
	info := agent.Verdict{Verdict: "anomaly", Severity: "info", Confidence: "high", Causes: []agent.Cause{{Text: "killed at its limit", Evidence: []string{"E1"}}}}

	kept, notes := agent.Verify(info, p, oom, config.SeverityWarning)
	if kept.Severity != "warning" || !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "raised to warning") }) {
		t.Errorf("severity %s, notes %v: want warning, raised for the OOM kill", kept.Severity, notes)
	}
	expected := info
	expected.Verdict = "expected"
	if kept, _ := agent.Verify(expected, p, oom, config.SeverityWarning); kept.Severity != "info" {
		t.Errorf("an expected verdict became %s: feedback and past noise must still quiet a fault", kept.Severity)
	}
	if kept, _ := agent.Verify(info, p, candidate(false), config.SeverityWarning); kept.Severity != "info" {
		t.Errorf("without a fault signal the severity became %s", kept.Severity)
	}
	expiredCert := candidate(false)
	expiredCert.Signals = append(expiredCert.Signals, detect.Signal{ID: "cert", Detector: detect.DetectorSignature, Name: "tls_expired", Start: now})
	if kept, _ := agent.Verify(info, p, expiredCert, config.SeverityWarning); kept.Severity != "info" {
		t.Errorf("a signature that isn't a fault raised the severity to %s", kept.Severity)
	}
	outsiders := agent.Verdict{Verdict: "anomaly", Severity: "info", Causes: []agent.Cause{{Text: "a crawler", Evidence: []string{"E2"}}}}
	if kept, _ := agent.Verify(outsiders, p, oom, config.SeverityWarning); kept.Severity != "info" {
		t.Errorf("evidence outsiders wrote carried a notification: severity %s", kept.Severity)
	}
}

func TestVerifyWrappedQuotes(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "signal", "error message from host=web1.example.com/unit=docker.service far above its usual rate",
		`"[resolver] failed to query external DNS server" (137 lines in 15m, usually about 4.0; such as "time=\"2026-11-07T22:19:35Z\" `+
			`level=error msg=\"[resolver] failed to query external DNS server\" dns-server=\"udp:[ip_0de1]:53\" `+
			`error=\"read udp [ip_7ba0]:35666->[ip_0de1]:53: i/o timeout\"")`, false)
	v := agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "medium", Title: "t", Summary: "s", Causes: []agent.Cause{
		{Text: "the resolver times out", Evidence: []string{"E1"}, Quotes: []string{
			`"[resolver] failed to query external DNS server"`,
			`"error=\"read udp [ip_7ba0]:35666->[ip_0de1]:53: i/o timeout\""`,
		}},
		{Text: "far more than usual", Evidence: []string{"E1"}, Quotes: []string{`"137 lines in 15m, usually about 4.0"`, `"read udp … i/o timeout"`}},
		{Text: "reworded", Evidence: []string{"E1"}, Quotes: []string{`"error: read udp timed out"`}},
	}}
	kept, notes := agent.Verify(v, p, candidate(false), config.SeverityWarning)
	if len(kept.Causes) != 2 || kept.Causes[0].Text != "the resolver times out" || kept.Causes[1].Text != "far more than usual" {
		t.Errorf("kept %+v, notes %v: want the two causes with wrapped quotes", kept.Causes, notes)
	}
	if want := `cause 3 dropped: the quote ‘"error: read udp timed out"’ isn't in E1`; len(notes) != 1 || notes[0] != want {
		t.Errorf("notes %q, want %q", notes, want)
	}
}

// TestVerifyRecitesNumbers adds the item holding a number or a time a cause didn't cite, preferring an exact match to
// a rounded one. A number no item holds still drops the cause, and so does one only a clock time holds: 16:30 holds
// no 30 of anything.
func TestVerifyRecitesNumbers(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "signal", "resolver errors far above their usual rate", "137 lines in 15m, usually about 4.0\nstarted 2026-11-07 17:10", false)
	p.Add(r, "tool", "query_metrics", "about 270 queries a minute", false)
	p.Add(r, "tool", "query_logs", "268 lines in the last 120 minutes, 1 templates", false)
	p.Add(r, "series", "the values behind", "16:25  3.1\n16:30  3.4\n16:35  23.0", false)
	v := agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "medium", Title: "t", Summary: "s", Causes: []agent.Cause{
		{Text: "268 timeouts in two hours", Evidence: []string{"E1"}},
		{Text: "about 271 queries a minute", Evidence: []string{"E1"}},
		{Text: "999 lines", Evidence: []string{"E1"}},
		{Text: "the jump at 17:10 to 23.0 a second", Evidence: []string{"E4"}},
		{Text: "a restart 30 seconds before", Evidence: []string{"E1"}},
	}}
	kept, notes := agent.Verify(v, p, candidate(false), config.SeverityWarning)
	if len(kept.Causes) != 3 || !slices.Equal(kept.Causes[0].Evidence, []string{"E1", "E3"}) || !slices.Equal(kept.Causes[1].Evidence, []string{"E1", "E2"}) ||
		!slices.Equal(kept.Causes[2].Evidence, []string{"E4", "E1"}) {
		t.Errorf("kept %+v: want the first, second and fourth, with E3, E2 and E1 added", kept.Causes)
	}
	want := []string{
		"cause 1: its number 268 is in E3, which it didn't cite; added",
		"cause 2: its number 271 is in E2, which it didn't cite; added",
		"cause 3 dropped: the number 999 isn't in E1",
		"cause 4: its time 17:10 is in E1, which it didn't cite; added",
		"cause 5 dropped: the number 30 isn't in E1",
	}
	if !slices.Equal(notes, want) {
		t.Errorf("notes %q, want %q", notes, want)
	}
}

// TestVerifyScaledNumbers checks that a number a model wrote in a larger unit matches the cited value it came from,
// and that no uncited item is added for a number that's only near one of its own, such as a line number.
func TestVerifyScaledNumbers(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "context", "the lines around the first one", `File "/usr/lib/python3/ssl.py", line 793, in urlopen`, false)
	p.Add(r, "tool", "query_metrics", "min 251105280, median 936001536, max 975327232: 800227328 800010240 974991360", false)
	p.Add(r, "tool", "query_metrics", "p95 1840 ms; share busy 0.9695", false)
	v := agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "medium", Title: "t", Summary: "s", Causes: []agent.Cause{
		{Text: "memory grew from ~800 MiB toward ~975 MiB", Evidence: []string{"E2"}},
		{Text: "p95 of 1.84 s while 97% busy", Evidence: []string{"E3"}},
		{Text: "memory went from 800 MB to 1.2 GB", Evidence: []string{"E2"}},
		{Text: "about 790 retries", Evidence: []string{"E3"}}, // near only the log context's line 793: chance
	}}
	kept, notes := agent.Verify(v, p, candidate(false), config.SeverityWarning)
	if len(kept.Causes) != 2 || !slices.Equal(kept.Causes[0].Evidence, []string{"E2"}) || !slices.Equal(kept.Causes[1].Evidence, []string{"E3"}) {
		t.Errorf("kept %+v: want the first two, citing what they cited", kept.Causes)
	}
	if want := []string{"cause 3 dropped: the number 1.2 isn't in E2", "cause 4 dropped: the number 790 isn't in E3"}; !slices.Equal(notes, want) {
		t.Errorf("notes %q, want %q", notes, want)
	}
}

// TestVerifyPercentOfOne checks that a percentage matches a fraction, not a 1 that's a count or part of a name.
func TestVerifyPercentOfOne(t *testing.T) {
	r, _ := redact.New(nil, nil)
	p := &agent.Pack{}
	p.Add(r, "signal", "disk / on web1 is 91.2% full", "1 filesystem, share in use 0.912", false)
	v := agent.Verdict{Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "t", Summary: "s", Causes: []agent.Cause{
		{Text: "It's 91% full", Evidence: []string{"E1"}},
		{Text: "It's 99% full", Evidence: []string{"E1"}},
	}}
	kept, notes := agent.Verify(v, p, candidate(false), config.SeverityWarning)
	if len(kept.Causes) != 1 || !slices.Equal(notes, []string{"cause 2 dropped: the number 99 isn't in E1"}) {
		t.Errorf("kept %+v, notes %q", kept.Causes, notes)
	}
}

// TestTriageSpans traces a triage as an agent: gathering the evidence, the tool it called and the verifier go under
// it, and it ends with the verdict.
func TestTriageSpans(t *testing.T) {
	rec := tracingtest.Record(t)
	answer := `{"verdict":"anomaly","severity":"critical","confidence":"high","title":"Disk on web1 filling",` +
		`"summary":"The root disk on web1 is 91.2% full.","causes":[{"text":"It's 91.2% full","evidence":["E1"],"quotes":["91.2% full"]}],"next_checks":[]}`
	c := &calls{fake: fake{replies: []string{answer}}, toolName: "query_metrics", toolArgs: `{"query":"node_filesystem_avail_bytes"}`}
	tr := triager(t, c, config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema})
	r, _ := redact.New(nil, nil)
	cand := candidate(false)
	ctx, span := tr.StartTriage(t.Context(), cand)
	p := (&agent.Builder{Sources: detect.Sources{Metrics: series{}}, Redact: r, Location: time.UTC}).Build(ctx, cand, nil, now)
	cs, err := tr.Triage(ctx, cand, p, config.SeverityWarning)
	agent.EndTriage(span, cs, err)
	if err != nil {
		t.Fatal(err)
	}
	root := tracingtest.Named(rec, "invoke_agent triage")
	if len(root) != 1 {
		t.Fatalf("spans: %v", rec.Ended())
	}
	a := root[0]
	for k, want := range map[string]string{
		"gen_ai.operation.name": "invoke_agent", "detective.candidate": "c1", "detective.verdict": "anomaly", "detective.severity": "warning",
		"detective.tool_calls": "1",
	} {
		if got := tracingtest.Attr(a, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, name := range []string{"build evidence", "execute_tool query_metrics", "verify"} {
		s := tracingtest.Named(rec, name)
		if len(s) != 1 || s[0].Parent().SpanID() != a.SpanContext().SpanID() {
			t.Errorf("%s isn't under the agent's span: %v", name, s)
		}
	}
	tool := tracingtest.Named(rec, "execute_tool query_metrics")[0]
	if tracingtest.Attr(tool, "gen_ai.tool.call.arguments") != `{"query":"node_filesystem_avail_bytes"}` ||
		!strings.Contains(tracingtest.Attr(tool, "gen_ai.tool.call.result"), "min 10") {
		t.Errorf("tool span = %v", tool.Attributes())
	}
	if v := tracingtest.Named(rec, "verify")[0]; tracingtest.Attr(v, "detective.severity.asked") != "critical" {
		t.Errorf("verify span = %v, want the lowered severity", v.Attributes())
	}
}

// observed records what a triager tells its observer.
type observed struct {
	tools    []string
	endings  []string
	verified []agent.Verification
}

func (o *observed) ToolCall(tool, outcome string) { o.tools = append(o.tools, tool+" "+outcome) }
func (o *observed) Ended(ending string)           { o.endings = append(o.endings, ending) }
func (o *observed) Verified(v agent.Verification) { o.verified = append(o.verified, v) }

// script answers each request with its next reply: tool calls when it has names, else the text.
type script struct {
	replies [][]string
	n       int
	reqs    []llm.Request
}

func (s *script) Chat(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.reqs = append(s.reqs, req)
	reply := s.replies[min(s.n, len(s.replies)-1)]
	s.n++
	if len(req.Tools) > 0 && len(reply) > 0 && !strings.HasPrefix(reply[0], "{") {
		var calls []llm.ToolCall
		for i, name := range reply {
			calls = append(calls, llm.ToolCall{ID: fmt.Sprint("c", i), Type: "function", Function: llm.FunctionCall{Name: name, Arguments: `{"query":"up"}`}})
		}
		return &llm.Response{Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", ToolCalls: calls}, FinishReason: "tool_calls"}}}, nil
	}
	return &llm.Response{Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", Content: reply[len(reply)-1]}, FinishReason: "stop"}}}, nil
}

// TestTriageBudget: the model is told how many tools it may call: rounds of up to 4 with native tools, one call an
// answer in the prompt protocol.
func TestTriageBudget(t *testing.T) {
	answer := `{"verdict":"expected","severity":"info","confidence":"high","title":"Nightly backup","summary":"A backup.","causes":[],"next_checks":[]}`
	s := &script{replies: [][]string{{"query_metrics", "query_metrics"}, {answer}}}
	tr := triager(t, s, config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema})
	if _, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if system := s.reqs[0].Messages[0].Content; !strings.Contains(system, "You can call tools in up to 3 rounds, up to 4 in each") ||
		!strings.Contains(system, "make them in the same round") {
		t.Errorf("the system prompt doesn't give the budget: %q", system)
	}

	f := &fake{replies: []string{answer}}
	tr = triager(t, f, config.LLMFeatures{Tools: config.ToolsPrompt, ResponseFormat: config.ResponseFormatNone})
	if _, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if system := f.reqs[0].Messages[0].Content; !strings.Contains(system, "You can call tools in up to 3 answers, one in each") {
		t.Errorf("the system prompt doesn't give the budget: %q", system)
	}
}

// none answers every range query with nothing.
type none struct{}

func (none) Range(context.Context, string, time.Time, time.Time, time.Duration) ([]query.Series, error) {
	return nil, nil
}

// TestTriageObserved checks what a triage tells its observer: each tool call's outcome, how the conversation ended,
// and what the verifier did.
func TestTriageObserved(t *testing.T) {
	answer := `{"verdict":"anomaly","severity":"critical","confidence":"high","title":"Disk on web1 filling",` +
		`"summary":"The root disk on web1 is 91.2% full.","causes":[{"text":"It's 91.2% full","evidence":["E1"],"quotes":["91.2% full"]},` +
		`{"text":"It's 99% full","evidence":["E1"]}],"next_checks":[]}`
	native := config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema}
	pack := func() *agent.Pack {
		r, _ := redact.New(nil, nil)
		p := &agent.Pack{Candidate: "c1"}
		p.Add(r, "signal", "disk / on web1 is 91.2% full and rising", "disk / on web1 is 91.2% full and rising", false)
		return p
	}

	// A tool with an answer, one finding nothing, a tool that doesn't exist, and a fifth call past the limit; then the
	// verdict, with one cause the verifier drops and critical lowered.
	o := &observed{}
	tr := triager(t, &script{replies: [][]string{{"query_metrics", "query_metrics", "magic", "query_metrics", "query_metrics"}, {answer}}}, native)
	tr.Observer = o
	if _, err := tr.Triage(context.Background(), candidate(false), pack(), config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if want := []string{"query_metrics ok", "query_metrics ok", "other error", "query_metrics ok", "query_metrics refused"}; !slices.Equal(o.tools, want) {
		t.Errorf("tool calls %q, want %q", o.tools, want)
	}
	if !slices.Equal(o.endings, []string{agent.EndingAnswered}) || len(o.verified) != 1 {
		t.Fatalf("endings %q, verifications %+v", o.endings, o.verified)
	}
	if v := o.verified[0]; v.Kept != 1 || !slices.Equal(v.Drops, []string{agent.DropNumber}) || !slices.Equal(v.Lowered, []string{agent.LoweredNotDeterministic}) {
		t.Errorf("verification %+v: want one kept, one dropped for its number, critical lowered", v)
	}

	// Tools until the rounds run out, then the verdict asked for; an empty answer from the metrics store.
	o = &observed{}
	r, _ := redact.New(nil, nil)
	empty := &agent.Tools{Sources: detect.Sources{Metrics: none{}}, Now: func() time.Time { return now }, Location: time.UTC}
	tr = agent.NewTriager(&script{replies: [][]string{{"query_metrics"}, {"query_metrics"}, {"query_metrics"}, {answer}}},
		&config.LLM{Model: "m", Features: native, MaxToolRounds: 3}, empty, r, "")
	tr.Observer = o
	if _, err := tr.Triage(context.Background(), candidate(false), pack(), config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.endings, []string{agent.EndingForcedFinal}) || len(o.tools) != 3 || o.tools[0] != "query_metrics empty" {
		t.Errorf("endings %q, tool calls %q: want the verdict asked for after three empty answers", o.endings, o.tools)
	}

	// An unusable verdict, repaired.
	bad := `{"verdict":"broken","severity":"warning","confidence":"high","title":"x","summary":"s","causes":[],"next_checks":[]}`
	good := `{"verdict":"expected","severity":"warning","confidence":"medium","title":"Nightly backup","summary":"A backup.","causes":[],"next_checks":[]}`
	o = &observed{}
	tr = triager(t, &fake{replies: []string{bad, good}}, config.LLMFeatures{Tools: config.ToolsPrompt, ResponseFormat: config.ResponseFormatNone})
	tr.Observer = o
	if _, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.endings, []string{agent.EndingRepaired}) || !slices.Equal(o.verified[0].Lowered, []string{agent.LoweredNotAnomaly}) {
		t.Errorf("endings %q, verification %+v", o.endings, o.verified)
	}

	// A repair that doesn't fix it.
	o = &observed{}
	tr = triager(t, &fake{replies: []string{bad, bad}}, config.LLMFeatures{Tools: config.ToolsPrompt, ResponseFormat: config.ResponseFormatNone})
	tr.Observer = o
	if _, err := tr.Triage(context.Background(), candidate(false), &agent.Pack{}, config.SeverityWarning); err == nil {
		t.Fatal("a repair that didn't fix the answer passed")
	}
	if !slices.Equal(o.endings, []string{agent.EndingFailed}) || len(o.verified) != 0 {
		t.Errorf("endings %q, verifications %+v", o.endings, o.verified)
	}
}

// failing answers every range query with an error.
type failing struct{}

func (failing) Range(context.Context, string, time.Time, time.Time, time.Duration) ([]query.Series, error) {
	return nil, errors.New("the metrics store is down")
}

// TestBuilderReportsMissingEvidence tells Missing about the series it couldn't read.
func TestBuilderReportsMissingEvidence(t *testing.T) {
	r, _ := redact.New(nil, nil)
	var missing []string
	b := &agent.Builder{Sources: detect.Sources{Metrics: failing{}}, Redact: r, Location: time.UTC, Missing: func(item string) { missing = append(missing, item) }}
	c := candidate(false)
	c.Signals[0].Query = "node_filesystem_avail_bytes"
	b.Build(context.Background(), c, nil, now)
	if !slices.Equal(missing, []string{"series"}) {
		t.Errorf("missing %q, want the series", missing)
	}
}

// TestTriageAlertNotes: a candidate holding an alert is asked for a note on it, in the system prompt's schema and the
// request's, and keeps the note on its alert, matched by name however the model wrote it; one without alerts is asked
// for the verdict as before, without the field.
func TestTriageAlertNotes(t *testing.T) {
	features := config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema}
	r, _ := redact.New(nil, nil)
	tools := &agent.Tools{Sources: detect.Sources{Metrics: series{}}, Now: func() time.Time { return now }, Location: time.UTC}
	// asked triages c twice, with tool rounds and without, and returns the first's system prompt, the second's schema
	// and its case.
	asked := func(c correlate.Candidate, reply string) (string, string, *agent.Case) {
		f := &fake{replies: []string{reply}}
		if _, err := triager(t, f, features).Triage(context.Background(), c, &agent.Pack{}, config.SeverityWarning); err != nil {
			t.Fatal(err)
		}
		g := &fake{replies: []string{reply}}
		cs, err := agent.NewTriager(g, &config.LLM{Model: "m", Features: features}, tools, r, "").Triage(context.Background(), c, &agent.Pack{}, config.SeverityWarning)
		if err != nil {
			t.Fatal(err)
		}
		return f.reqs[0].Messages[0].Content, fmt.Sprint(g.reqs[0].ResponseFormat.JSONSchema.Schema), cs
	}
	plain := `{"verdict":"anomaly","severity":"warning","confidence":"high","title":"Disk on web1 filling",` +
		`"summary":"The root disk on web1 is 91.2% full.","causes":[],"next_checks":[]}`
	if system, schema, _ := asked(candidate(false), plain); strings.Contains(system, `"alerts"`) || strings.Contains(schema, "alerts") {
		t.Errorf("a candidate without alerts is asked for notes on them: %v", schema)
	}

	c := candidate(false)
	c.Signals = append(c.Signals, detect.Signal{ID: "alert/DiskFull/a", Detector: "alert", Name: "DiskFull", Start: now.Add(-time.Minute), Summary: "the alert DiskFull is firing"})
	noted := strings.TrimSuffix(plain, "}") + `,"alerts":[{"alert":"disk full","text":"The root disk on web1 is filling as usage rose from 10 to 40."},` +
		`{"alert":"Elsewhere","text":"Not this candidate's."}]}`
	system, schema, cs := asked(c, noted)
	if !strings.Contains(system, `"alerts"`) || !strings.Contains(schema, "alerts") {
		t.Errorf("a candidate holding an alert isn't asked for a note on it: %v", schema)
	}
	if want := []agent.AlertNote{{Alert: "DiskFull", Text: "The root disk on web1 is filling as usage rose from 10 to 40."}}; !slices.Equal(cs.Verdict.Alerts, want) {
		t.Errorf("notes kept %+v, want %+v", cs.Verdict.Alerts, want)
	}
	if !slices.ContainsFunc(cs.Problems, func(p string) bool { return strings.Contains(p, `no alert "Elsewhere"`) }) {
		t.Errorf("the note on an alert the candidate doesn't hold was dropped without a word: %q", cs.Problems)
	}
}

// TestAlertNotesOfARule: people get one message a rule, so when a rule has several alerts on the candidate, the evidence
// asks for one note on them all, and the notes a model writes for each anyway are joined.
func TestAlertNotesOfARule(t *testing.T) {
	red, _ := redact.New(nil, nil)
	alert := func(id, name string) detect.Signal {
		return detect.Signal{ID: id, Detector: "alert", Name: name, Start: now, Summary: "the alert " + name + " is firing"}
	}
	asked := func(sigs ...detect.Signal) string {
		b := &agent.Builder{Redact: red, Location: time.UTC}
		for _, e := range b.Build(t.Context(), correlate.Candidate{ID: "c", Start: now, Signals: sigs}, nil, now).Items {
			if e.Title == "alerts to answer" {
				return e.Text
			}
		}
		return ""
	}
	if got := asked(alert("a", "Rebooted"), alert("b", "DiskFull")); !strings.Contains(got, "own rules: Rebooted, DiskFull. Give each") || strings.Contains(got, "one entry") {
		t.Errorf("with one alert a rule, asked %q", got)
	}
	if got := asked(alert("a", "Rebooted"), alert("b", "DiskFull"), alert("c", "Rebooted")); !strings.Contains(got, "own rules: Rebooted, DiskFull. Give each") ||
		!strings.Contains(got, "one entry") || !strings.Contains(got, "(Rebooted has 2)") {
		t.Errorf("with two alerts of a rule, asked %q", got)
	}

	c := correlate.Candidate{ID: "c", Start: now, Signals: []detect.Signal{alert("a", "Rebooted"), alert("b", "Rebooted"), alert("c", "Rebooted"), alert("d", "DiskFull")}}
	for _, tc := range []struct {
		name  string
		notes []agent.AlertNote
		want  []agent.AlertNote
	}{
		{
			"one for all",
			[]agent.AlertNote{{Alert: "Rebooted", Text: "sw1, sw2 and ap1 lost power."}, {Alert: "DiskFull", Text: "Logs grew."}},
			[]agent.AlertNote{{Alert: "Rebooted", Text: "sw1, sw2 and ap1 lost power."}, {Alert: "DiskFull", Text: "Logs grew."}},
		},
		{
			"one for each",
			[]agent.AlertNote{
				{Alert: "Rebooted", Text: "sw1 rebooted at 10:01. The site lost power"},
				{Alert: "DiskFull", Text: "Logs grew."},
				{Alert: "rebooted", Text: " sw2 rebooted with it. Its uptime is 5 minutes. "},
				{Alert: "Rebooted", Text: "ap1 did too."},
			},
			[]agent.AlertNote{{Alert: "Rebooted", Text: "sw1 rebooted at 10:01. The site lost power. sw2 rebooted with it. ap1 did too."}, {Alert: "DiskFull", Text: "Logs grew."}},
		},
		{
			"the same for each",
			[]agent.AlertNote{{Alert: "Rebooted", Text: "The site lost power."}, {Alert: "Rebooted", Text: "The site lost power."}, {Alert: "Rebooted", Text: " "}},
			[]agent.AlertNote{{Alert: "Rebooted", Text: "The site lost power."}},
		},
	} {
		got, problems := agent.Verify(agent.Verdict{Verdict: "anomaly", Severity: "warning", Alerts: tc.notes}, &agent.Pack{}, c, config.SeverityWarning)
		if !slices.Equal(got.Alerts, tc.want) {
			t.Errorf("%s: kept %+v, want %+v", tc.name, got.Alerts, tc.want)
		}
		if len(problems) > 0 {
			t.Errorf("%s: noted %q, though nothing was dropped", tc.name, problems)
		}
	}

	// Three notes on one rule and one on nobody's: one kept, two joined, one dropped.
	answer := `{"verdict":"anomaly","severity":"warning","confidence":"high","title":"Reboots","summary":"Three rebooted.","causes":[],"next_checks":[],"alerts":[` +
		`{"alert":"Rebooted","text":"sw1."},{"alert":"Rebooted","text":"sw2."},{"alert":"Rebooted","text":"ap1."},{"alert":"Elsewhere","text":"No."}]}`
	tr := triager(t, &fake{replies: []string{answer}}, config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema})
	o := &observed{}
	tr.Observer = o
	if _, err := tr.Triage(t.Context(), c, &agent.Pack{}, config.SeverityWarning); err != nil {
		t.Fatal(err)
	}
	if v := o.verified; len(v) != 1 || v[0].AlertNotes != 1 || v[0].AlertNotesJoined != 2 || v[0].AlertNotesDropped != 1 {
		t.Errorf("counted %+v, want 1 kept, 2 joined and 1 dropped", v)
	}
}

// moved answers like a target whose labels changed: the old labels' series went down and ended, the new ones' began
// up while the old was still there, and a third has a hole in it.
type moved struct{}

func (moved) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	old := query.Series{Labels: map[string]string{"job": "shop", "zone": "a"}}
	next := query.Series{Labels: map[string]string{"job": "shop", "zone": "b"}}
	holed := query.Series{Labels: map[string]string{"job": "shop", "zone": "c"}}
	whole := query.Series{Labels: map[string]string{"job": "shop", "zone": "d"}}
	for i, t := 0, start; !t.After(end); i, t = i+1, t.Add(step) {
		one := query.Point{T: t, V: 1}
		switch {
		case i < 27:
			old.Points = append(old.Points, one)
		case i < 29:
			old.Points = append(old.Points, query.Point{T: t, V: 0})
		}
		if i >= 28 {
			next.Points = append(next.Points, one)
		}
		if i < 3 || i > 5 {
			holed.Points = append(holed.Points, one)
		}
		whole.Points = append(whole.Points, one)
	}
	return []query.Series{old, next, holed, whole}, nil
}

// TestQueryMetricsSaysWhereValuesEnd: a series that ended doesn't read as its last value now, nor one that began
// late as if its first value were the range's first.
func TestQueryMetricsSaysWhereValuesEnd(t *testing.T) {
	tools := &agent.Tools{Sources: detect.Sources{Metrics: moved{}}, Now: func() time.Time { return now }, Location: time.UTC}
	got, err := tools.Call(t.Context(), "query_metrics", []byte(`{"query": "up{job=\"shop\"}", "hours": 1}`))
	if err != nil {
		t.Fatal(err)
	}
	want := "4 series, values every 2m0s from 11:00 to 12:00, v×N for N steps in a row at v, – where a series has none\n" +
		"{job=shop zone=a} min 0, median 1, max 1, no value after 11:56: 1×27 0 0 – –\n" +
		"{job=shop zone=b} min 1, median 1, max 1, no value before 11:56: –×28 1×3\n" +
		"{job=shop zone=c} min 1, median 1, max 1: 1×3 –×3 1×25\n" +
		"{job=shop zone=d} min 1, median 1, max 1: 1×31\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// repeating answers like a store that repeats a last sample for five minutes, and less with a shorter lookback: gone
// failed once and went away, slow is sampled every five minutes, and steady every minute.
type repeating struct{ failing bool }

func (r repeating) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	return repeating{}.RangeLookback(ctx, q, start, end, step, 5*time.Minute)
}

func (r repeating) RangeLookback(_ context.Context, _ string, start, end time.Time, step, lookback time.Duration) ([]query.Series, error) {
	if r.failing {
		return nil, errors.New("too many requests")
	}
	gone := query.Series{Labels: map[string]string{"target": "gone"}}
	slow := query.Series{Labels: map[string]string{"target": "slow"}}
	steady := query.Series{Labels: map[string]string{"target": "steady"}}
	last := end.Add(-4 * time.Minute) // gone's failed scrape
	for t := start; !t.After(end); t = t.Add(step) {
		switch age := t.Sub(last); {
		case age < 0:
			gone.Points = append(gone.Points, query.Point{T: t, V: 1})
		case age < lookback:
			gone.Points = append(gone.Points, query.Point{T: t, V: 0})
		}
		if t.Sub(t.Truncate(5*time.Minute)) < lookback {
			slow.Points = append(slow.Points, query.Point{T: t, V: 1})
		}
		steady.Points = append(steady.Points, query.Point{T: t, V: 1})
	}
	return []query.Series{gone, slow, steady}, nil
}

// TestQueryMetricsEndsAtTheLastSample: the minutes a store repeats a last sample for aren't a target failing on, and
// a series sampled more slowly than the lookback isn't cut or full of holes for it.
func TestQueryMetricsEndsAtTheLastSample(t *testing.T) {
	at := now.Add(3 * time.Minute) // slow's last sample is 3 minutes old, more than the lookback
	call := func(src detect.Source) string {
		t.Helper()
		tools := &agent.Tools{Sources: detect.Sources{Metrics: src}, Now: func() time.Time { return at }, Location: time.UTC}
		got, err := tools.Call(t.Context(), "query_metrics", []byte(`{"query": "up", "hours": 1}`))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	head := "3 series, values every 2m0s from 11:03 to 12:03, v×N for N steps in a row at v"
	rest := "{target=slow} min 1, median 1, max 1: 1×31\n{target=steady} min 1, median 1, max 1: 1×31\n"
	if got, want := call(repeating{}), head+", – where a series has none\n"+
		"{target=gone} min 0, median 1, max 1, no value after 12:01: 1×28 0 0 –\n"+rest; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got, want := call(repeating{failing: true}), head+"\n{target=gone} min 0, median 1, max 1: 1×28 0×3\n"+rest; got != want {
		t.Errorf("when the second query fails, got\n%s\nwant the first's answer as it is\n%s", got, want)
	}
}

// TestSeriesEvidenceSaysWhereValuesEnd: the evidence's table of a signal's values ends at its last sample too, and
// says so, as its rows alone don't.
func TestSeriesEvidenceSaysWhereValuesEnd(t *testing.T) {
	r, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(3 * time.Minute) // as in TestQueryMetricsEndsAtTheLastSample
	table := func(src detect.Source, target string) string {
		t.Helper()
		c := correlate.Candidate{ID: "c1", Signals: []detect.Signal{{
			ID: "s1", Detector: config.DetectorHealth, Name: "scrape_failing", Summary: "a target is down", Query: "up",
			Labels: map[string]string{"target": target}, Start: at.Add(-6 * time.Minute), // so the last row, 5 minutes on, falls on a repeated value
		}}}
		p := (&agent.Builder{Sources: detect.Sources{Metrics: src}, Redact: r, Location: time.UTC}).Build(t.Context(), c, nil, at)
		for _, e := range p.Items {
			if e.Kind == "series" {
				return e.Text
			}
		}
		t.Fatalf("no series in %+v", p.Items)
		return ""
	}
	for _, tc := range []struct {
		src        repeating
		target     string
		head, last string
	}{
		{repeating{}, "gone", "every 5m0s from 09:57 to 12:02, no value after 11:57; min 1, median 1, max 1\n", "11:57  1  <- during the signal\n"},
		{repeating{}, "steady", "every 5m0s from 09:57 to 12:02; min 1, median 1, max 1\n", "12:02  1  <- during the signal\n"},
		{repeating{failing: true}, "gone", "every 5m0s from 09:57 to 12:02; min 0, median 1, max 1\n", "12:02  0  <- during the signal\n"},
	} {
		if got := table(tc.src, tc.target); !strings.HasPrefix(got, tc.head) || !strings.HasSuffix(got, "\n"+tc.last) {
			t.Errorf("%s, second query failing %v: got\n%s\nwant it to begin\n%s\nand end\n%s", tc.target, tc.src.failing, got, tc.head, tc.last)
		}
	}
}

// TestQueryMetricsSaysTheDay: a range over midnight gives its times with their dates; over 24 hours, it would
// otherwise run from a time to the same time.
func TestQueryMetricsSaysTheDay(t *testing.T) {
	tools := &agent.Tools{Sources: detect.Sources{Metrics: moved{}}, Now: func() time.Time { return now }, Location: time.UTC}
	got, err := tools.Call(t.Context(), "query_metrics", []byte(`{"query": "up", "hours": 24}`))
	if err != nil {
		t.Fatal(err)
	}
	from, to := now.Add(-24*time.Hour).Format("2006-01-02 15:04"), now.Format("2006-01-02 15:04")
	if !strings.HasPrefix(got, "4 series, values every 48m0s from "+from+" to "+to+",") ||
		!strings.Contains(got, "zone=a} min 0, median 1, max 1, no value after "+now.Add(-96*time.Minute).Format("2006-01-02 15:04")+":") {
		t.Errorf("got\n%s", got)
	}
}
