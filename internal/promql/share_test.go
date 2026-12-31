package promql_test

import (
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/promql"
)

const failing = `(
  sum by (service) (rate(calls_total{kind=~"SERVER|CONSUMER",code="ERROR"}[4m]))
  or 0 * sum by (service) (rate(calls_total{kind=~"SERVER|CONSUMER"}[4m]))
)
/ (sum by (service) (rate(calls_total{kind=~"SERVER|CONSUMER"}[4m])) > 0.1)`

// TestCountShare: a failure share gives its two sides, its window and the label only one side filters on, and its
// counts over another window.
func TestCountShare(t *testing.T) {
	sh, ok := promql.CountShare(failing)
	if !ok || sh.Window != 4*time.Minute || !slices.Equal(sh.Filtered, []string{"code"}) {
		t.Fatalf("got %+v, %v", sh, ok)
	}
	part, whole, times := sh.Counts(12 * time.Minute)
	wantPart := `(
  sum by (service) (rate(calls_total{kind=~"SERVER|CONSUMER",code="ERROR"}[12m]))
  or 0 * sum by (service) (rate(calls_total{kind=~"SERVER|CONSUMER"}[12m]))
)`
	if part != wantPart || whole != `(sum by (service) (rate(calls_total{kind=~"SERVER|CONSUMER"}[12m])) > 0.1)` || times != 720 {
		t.Errorf("counts %s\n/ %s\ntimes %g", part, whole, times)
	}
	inc, ok := promql.CountShare(`sum(increase(hits_total{result='hit'}[5m])) / sum(increase(hits_total[5m]))`)
	if _, _, times := inc.Counts(time.Hour); !ok || times != 1 || !slices.Equal(inc.Filtered, []string{"result"}) {
		t.Errorf("an increase: %+v, %v, times %g", inc, ok, times)
	}
	for name, q := range map[string]string{
		"not a division":    `sum(rate(a_total[5m]))`,
		"different metrics": `sum(rate(latency_sum[5m])) / sum(rate(latency_count[5m]))`,
		"time, not events":  `sum(rate(cpu_seconds_total{mode="idle"}[5m])) / sum(rate(cpu_seconds_total[5m]))`,
		"one minus":         `1 - sum(rate(a_total{x="1"}[5m])) / sum(rate(a_total[5m]))`,
		"a comparison":      `sum(rate(a_total{x="1"}[5m])) / sum(rate(a_total[5m])) > 0.1`,
		"matched on":        `sum by (h) (rate(a_total{x="1"}[5m])) / on (h) sum by (h) (rate(a_total[5m]))`,
		"by a number":       `sum(rate(a_total[5m])) / 60`,
		"averages":          `avg(rate(a_total{x="1"}[5m])) / avg(rate(a_total[5m]))`,
		"two windows":       `sum(rate(a_total{x="1"}[5m])) / sum(rate(a_total[1h]))`,
		"gauges":            `sum(a_bytes{x="1"}) / sum(a_bytes)`,
		"a subquery":        `sum(rate(a_total{x="1"}[5m:1m])) / sum(rate(a_total[5m:1m]))`,
		"two divisions":     `sum(rate(a_total{x="1"}[5m])) / sum(rate(a_total[5m])) / 2`,
		"in parentheses":    `(sum(rate(a_total{x="1"}[5m])) / sum(rate(a_total[5m])))`,
		"cut short":         `sum(rate(a_total{x="1"}[5m])) / sum(rate(a_total{x="1`,
	} {
		if sh, ok := promql.CountShare(q); ok {
			t.Errorf("%s: %s gave %+v", name, q, sh)
		}
	}
}

// TestMatchers: each selector's conditions, however they're quoted, but for the metric's name.
func TestMatchers(t *testing.T) {
	got := promql.Matchers(`a{b = "x,\"y", c!='z"'} + {__name__="d", e=~` + "`f.*`" + `} + g`)
	want := [][]promql.Matcher{{{"b", "=", `x,"y`}, {"c", "!=", `z"`}}, {{"e", "=~", "f.*"}}, {}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("got %q, want %q", got, want)
	}
}
