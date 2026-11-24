package metricml

import "testing"

// TestSelector: the selectors metricml.selectors takes, matched as PromQL does: anchored regular expressions, a
// missing label as "", every matcher needed; and what isn't a plain selector, refused.
func TestSelector(t *testing.T) {
	node := map[string]string{"__name__": "node_cpu_seconds_total", "job": "node-exporter", "host": "web1", "cpu": "0"}
	veth := map[string]string{"__name__": "node_network_receive_bytes_total", "job": "node-exporter", "device": "veth12ab"}
	bucket := map[string]string{"__name__": "http_request_duration_seconds_bucket", "job": "app"}
	for _, tc := range []struct {
		sel  string
		in   map[string]string
		want bool
	}{
		{`{job="node-exporter"}`, node, true},
		{`{job="node"}`, node, false},
		{`{job="node-exporter", __name__=~"node_(cpu|memory)_.+"}`, node, true},
		{`{job="node-exporter", __name__=~"node_(cpu|memory)"}`, node, false}, // anchored
		{`{job="node-exporter", device!~"veth.+|lo"}`, node, true},            // no device: ""
		{`{job="node-exporter", device!~"veth.+|lo"}`, veth, false},
		{`{device!=""}`, veth, true},
		{`{device!=""}`, node, false},
		{`{job="app", __name__!~".+_bucket"}`, bucket, false},
		{`node_cpu_seconds_total{cpu="0"}`, node, true},
		{`node_cpu_seconds_total`, veth, false},
		{` { job = 'node-exporter' , cpu=` + "`0`" + ` } `, node, true},
		{`{host="web\x31"}`, node, true},
	} {
		s, err := ParseSelector(tc.sel)
		if err != nil {
			t.Errorf("%s: %v", tc.sel, err)
			continue
		}
		if got := s.Matches(tc.in); got != tc.want {
			t.Errorf("%s on %v: %v, want %v", tc.sel, tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{``, `{}x`, `{job}`, `{job="x"`, `{job="x" host="y"}`, `{job=x}`, `{job=~"("}`, `rate(x[5m])`} {
		if _, err := ParseSelector(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
