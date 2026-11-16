package detect_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// lines is a log source over a fixed set of lines.
type lines []query.LogLine

func (ls lines) Lines(_ context.Context, _ string, start, end time.Time, limit int) ([]query.LogLine, bool, error) {
	var out []query.LogLine
	for _, l := range ls {
		if !l.T.Before(start) && l.T.Before(end) {
			out = append(out, l)
		}
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

var (
	dbLabels  = map[string]string{"host": "a", "compose_project": "db", "container_name": "postgres", "syslog_identifier": "0123456789ab"}
	appLabels = map[string]string{"host": "a", "compose_project": "shop", "container_name": "api"}
)

func intake(src lines, seedFrom, from time.Time) *detect.Intake {
	in := detect.NewIntake(settings(), src, []config.Scope{{Name: "all", Logs: `{host="a"}`}}, inventory.NewMapping(config.Entities{Preset: "compose"}))
	if err := in.Seed(context.Background(), seedFrom, from); err != nil {
		panic(err)
	}
	return in
}

func evaluate(t *testing.T, in *detect.Intake, from, to time.Time) detect.Result {
	t.Helper()
	var all detect.Result
	for cur := from; cur.Before(to); cur = cur.Add(time.Hour) {
		r := in.Evaluate(context.Background(), cur, cur.Add(time.Hour))
		for _, err := range r.Errors {
			t.Fatal(err)
		}
		all.Opened = append(all.Opened, r.Opened...)
		all.Closed = append(all.Closed, r.Closed...)
	}
	return all
}

func TestLogSignatures(t *testing.T) {
	at := day.Add(10 * time.Hour)
	src := lines{
		{T: at, Labels: dbLabels, Line: `could not write to file "pg_wal/xlogtemp.123": No space left on device`},
		{T: at.Add(time.Minute), Labels: dbLabels, Line: `could not write to file "pg_wal/xlogtemp.124": No space left on device`},
		{T: at.Add(2 * time.Minute), Labels: appLabels, Line: `GET /healthz 200`},
		// Routine lines that quote a signature's words aren't hits.
		{T: at.Add(3 * time.Minute), Labels: appLabels, Line: `level=info msg="skip loading plugin" error="EROFS unsupported: skip plugin"`},
		{T: at.Add(4 * time.Minute), Labels: appLabels, Line: `{"level":"debug","msg":"retrying write","err":"no space left on device"}`},
	}
	in := intake(src, day.Add(-time.Hour), day)
	res := evaluate(t, in, day, day.Add(12*time.Hour))
	if len(res.Opened) != 1 || len(res.Closed) != 1 {
		t.Fatalf("opened %d, closed %d", len(res.Opened), len(res.Closed))
	}
	s := res.Closed[0]
	if s.Detector != "signature" || s.Name != "disk_full" || !s.Critical || s.Value != 2 || s.Entity.Workload.Value != "postgres" ||
		s.Labels["syslog_identifier"] != "" {
		t.Errorf("signal = %+v", s)
	}
	// The lines are examples; the summary, a candidate's title, holds none of them.
	if !s.End.Equal(at.Add(time.Minute)) || len(s.Examples) != 2 || !strings.HasSuffix(s.Summary, ": 2 lines") || strings.Contains(s.Summary, "pg_wal") {
		t.Errorf("end %s, examples %v, summary %q", s.End, s.Examples, s.Summary)
	}
	// What the intake did, for metrics; then counting starts again.
	st := in.Stats()
	if st.Lines["all"] != len(src) || st.Signatures["disk_full"] != 2 || st.ReadsOK["all"] < 12 || len(st.ReadsFailed) != 0 {
		t.Errorf("stats = %+v", st)
	}
	if again := in.Stats(); again.Lines["all"] != 0 || again.Signatures["disk_full"] != 0 {
		t.Errorf("stats after a call = %+v, want them counted again from nothing", again)
	}
	if read := in.LastRead()["all"]; !read.Equal(day.Add(12 * time.Hour)) {
		t.Errorf("last read to %s", read)
	}
	// The first line without a level has waited for the classifier since 10:00.
	if w := in.OldestWaiting(day.Add(12 * time.Hour)); w != 2*time.Hour {
		t.Errorf("oldest waiting %s, want 2h", w)
	}
}

func TestNewErrorTemplates(t *testing.T) {
	var src lines
	// Learned during seeding: a routine error and an info message.
	for i := range 20 {
		ts := day.Add(-12*time.Hour + time.Duration(i)*30*time.Minute)
		src = append(src,
			query.LogLine{T: ts, Labels: appLabels, Line: fmt.Sprintf(`level=error msg="cache miss for key %d, refetching failed"`, i)},
			query.LogLine{T: ts, Labels: appLabels, Line: fmt.Sprintf(`level=info msg="served %d requests"`, i*10)},
		)
	}
	at := day.Add(9 * time.Hour)
	src = append(src,
		query.LogLine{T: at, Labels: appLabels, Line: `level=error msg="cache miss for key 77, refetching failed"`},
		query.LogLine{T: at, Labels: appLabels, Line: `level=info msg="feature flag beta enabled"`},
		query.LogLine{T: at.Add(time.Minute), Labels: appLabels, Line: `{"level":"error","msg":"payment provider returned 502 for order 1234","token":"s3cr3t-0123456789"}`},
		query.LogLine{T: at.Add(2 * time.Minute), Labels: appLabels, Line: `{"level":"error","msg":"payment provider returned 503 for order 1240"}`},
		// The same template from another project is new there too.
		query.LogLine{T: at.Add(3 * time.Minute), Labels: dbLabels, Line: `{"level":"error","msg":"payment provider returned 502 for order 99"}`},
	)
	in := intake(src, day.Add(-13*time.Hour), day)
	res := evaluate(t, in, day, day.Add(12*time.Hour))
	if len(res.Closed) != 2 {
		t.Fatalf("closed = %+v", res.Closed)
	}
	for _, s := range res.Closed {
		if s.Detector != "template" || !strings.Contains(s.Summary, `new error message`) || !strings.Contains(s.Summary, "payment provider returned <NUM>") {
			t.Errorf("signal = %+v", s)
		}
	}
	if res.Closed[0].Value != 2 || res.Closed[1].Value != 1 {
		t.Errorf("counts = %v, %v", res.Closed[0].Value, res.Closed[1].Value)
	}
	// The raw line is an example, with its secret masked, and not part of the summary.
	if ex := res.Closed[0].Examples[0]; strings.Contains(ex, "s3cr3t") || !strings.Contains(ex, `"token":"<redacted>"`) || strings.Contains(res.Closed[0].Summary, "order 1234") {
		t.Errorf("example %q, summary %q", ex, res.Closed[0].Summary)
	}
}

// An error that bursts every day is part of its usual range; a burst well past its usual busiest hour isn't.
func TestDailyBurstsAreUsual(t *testing.T) {
	burst := func(at time.Time, n int) (out lines) {
		for i := range n {
			out = append(out, query.LogLine{T: at.Add(time.Duration(i) * 10 * time.Second), Labels: appLabels, Line: fmt.Sprintf("dial tcp 192.0.2.%d: connection refused", i%250)})
		}
		return out
	}
	var src lines
	for d := range 7 {
		src = append(src, burst(day.Add(time.Duration(d-7)*24*time.Hour+time.Duration(3+d)*time.Hour), 60)...)
	}
	src = append(src, burst(day.Add(9*time.Hour), 60)...)
	src = append(src, burst(day.Add(15*time.Hour), 400)...)
	sort.Slice(src, func(i, j int) bool { return src[i].T.Before(src[j].T) })
	in := intake(src, day.Add(-7*24*time.Hour-time.Minute), day)
	res := evaluate(t, in, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Start.Before(day.Add(15*time.Hour)) {
		t.Fatalf("opened %+v, want only the burst well past the usual one", res.Opened)
	}
}

func TestErrorTemplateRate(t *testing.T) {
	var src lines
	// A known error about once an hour for a week, then 30 in ten minutes.
	for h := range 7 * 24 {
		src = append(src, query.LogLine{T: day.Add(-7*24*time.Hour + time.Duration(h)*time.Hour), Labels: appLabels, Line: fmt.Sprintf("upstream timeout after %dms", 1000+h)})
	}
	burst := day.Add(6 * time.Hour)
	for i := range 30 {
		src = append(src, query.LogLine{T: burst.Add(time.Duration(i) * 20 * time.Second), Labels: appLabels, Line: fmt.Sprintf("upstream timeout after %dms", 5000+i)})
	}
	in := intake(src, day.Add(-7*24*time.Hour-time.Minute), day)
	res := evaluate(t, in, day, day.Add(12*time.Hour))
	if len(res.Opened) != 1 || !strings.HasPrefix(res.Opened[0].Name, "rate/") {
		t.Fatalf("opened = %+v", res.Opened)
	}
	if s := res.Closed[0]; s.Start.Before(burst) || !strings.Contains(s.Summary, "far above its usual rate") {
		t.Errorf("signal = %+v", s)
	}
}

// A class decides what a line without a level is: an error with no error words counts, and a routine line that
// mentions one doesn't. Lines are counted by class.
func TestClassesDecideErrors(t *testing.T) {
	at := day.Add(10 * time.Hour)
	src := lines{
		{T: at, Labels: appLabels, Line: `replica set lost quorum, writes paused`},
		{T: at.Add(time.Minute), Labels: appLabels, Line: `query |= "error" served in 12ms`},
	}
	in := intake(src, day.Add(-time.Hour), day)
	in.SetClasses(map[string]string{
		`replica set lost quorum, writes paused`: detect.ClassError,
		`query |= "error" served in <NUM>`:       detect.ClassInfo,
	})
	res := evaluate(t, in, day, day.Add(12*time.Hour))
	if len(res.Opened) != 1 || !strings.Contains(res.Opened[0].Summary, "lost quorum") {
		t.Fatalf("opened %+v, want the quorum loss alone", res.Opened)
	}
	events := in.Events()
	if events[detect.EventKey{Group: "shop", Workload: "api", Class: detect.ClassError}] != 1 ||
		events[detect.EventKey{Group: "shop", Workload: "api", Class: detect.ClassInfo}] != 1 {
		t.Errorf("events = %v", events)
	}
}

// A template first seen live waits for its class, and goes to the front of the classifier's queue. Without a class
// in time, the keyword rule decides.
func TestNewTemplateWaitsForItsClass(t *testing.T) {
	at := day.Add(10 * time.Hour)
	src := lines{
		{T: at.Add(-30 * time.Minute), Labels: appLabels, Line: `cache warmed with 120 entries`},
		{T: at, Labels: appLabels, Line: `write failed: disk quota warning threshold reached`},
		{T: at.Add(time.Second), Labels: appLabels, Line: `replica set lost quorum, writes paused`},
		{T: at.Add(2 * time.Second), Labels: appLabels, Line: `upstream connect failed after 3 tries`},
	}
	ctx := context.Background()
	in := intake(src, day, day.Add(9*time.Hour))
	in.Wait = 15 * time.Minute
	if r := in.Evaluate(ctx, day.Add(9*time.Hour), at.Add(time.Minute)); len(r.Opened) != 0 {
		t.Fatalf("opened %+v before any class came", r.Opened)
	}
	if u := in.Unclassified(10); len(u) != 4 || u[3].Template != `cache warmed with <NUM> entries` {
		t.Errorf("queue = %+v, want the three waiting templates before the older one", u)
	}
	in.SetClasses(map[string]string{
		`write failed: disk quota warning threshold reached`: detect.ClassWarning,
		`replica set lost quorum, writes paused`:             detect.ClassError,
	})
	r := in.Evaluate(ctx, at.Add(time.Minute), at.Add(2*time.Minute))
	if len(r.Opened) != 1 || !strings.Contains(r.Opened[0].Summary, "lost quorum") || !r.Opened[0].Start.Equal(at.Add(time.Second)) {
		t.Fatalf("opened %+v, want the quorum loss from its first line", r.Opened)
	}
	r = in.Evaluate(ctx, at.Add(2*time.Minute), at.Add(20*time.Minute))
	if len(r.Opened) != 1 || !strings.Contains(r.Opened[0].Summary, "upstream connect failed") {
		t.Fatalf("opened %+v, want the unclassified failure decided by keywords", r.Opened)
	}
}

// spans records the ranges an intake reads.
type spans struct {
	calls   int
	longest time.Duration
}

func (s *spans) Lines(_ context.Context, _ string, start, end time.Time, _ int) ([]query.LogLine, bool, error) {
	s.calls++
	s.longest = max(s.longest, end.Sub(start))
	return nil, false, nil
}

// History is read an hour at a time, so a week of it at startup never sits in memory at once.
func TestSeedReadsAnHourAtATime(t *testing.T) {
	src := &spans{}
	in := detect.NewIntake(settings(), src, []config.Scope{{Name: "all", Logs: `{host="a"}`}}, inventory.NewMapping(config.Entities{Preset: "compose"}))
	if err := in.Seed(context.Background(), day.Add(-7*24*time.Hour), day.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if src.calls != 7*24+1 || src.longest != time.Hour {
		t.Errorf("%d reads, the longest %s; want 169, an hour", src.calls, src.longest)
	}
}
