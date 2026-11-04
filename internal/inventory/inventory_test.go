package inventory_test

import (
	"bytes"
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/testutil"
)

func TestResolveFirstLabelWins(t *testing.T) {
	m := inventory.NewMapping(config.Entities{Preset: "compose"})
	for _, tc := range []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{"host": "web1", "compose_project": "shop", "container_name": "shop-api-1", "compose_service": "api"}, "host=web1/compose_project=shop/container_name=shop-api-1"},
		{map[string]string{"host": "web1", "unit": "sshd.service", "syslog_identifier": "sshd"}, "host=web1/unit=sshd.service"},
		{map[string]string{"host": "switch1", "app_name": "dhcpd"}, "host=switch1/app_name=dhcpd"},
		{map[string]string{"job": "node", "instance": "web1:9100"}, "job=node"},
	} {
		if got := m.Resolve(inventory.SourceLoki, tc.labels).String(); got != tc.want {
			t.Errorf("Resolve(%v) = %s, want %s", tc.labels, got, tc.want)
		}
	}
}

func TestMappingOverrides(t *testing.T) {
	m := inventory.NewMapping(config.Entities{
		Preset:  "compose",
		Levels:  config.Levels{Group: []string{"stack"}},
		Sources: map[string]config.Levels{"loki": {Workload: []string{"app"}}},
	})
	if got := m.Levels["loki"]; !slices.Equal(got.Scope, []string{"host"}) || !slices.Equal(got.Group, []string{"stack"}) || !slices.Equal(got.Workload, []string{"app"}) {
		t.Errorf("loki levels = %+v", got)
	}
	if got := m.Levels["metrics"].Workload; got[0] != "container_name" {
		t.Errorf("metrics workload = %v, want the preset's", got)
	}
	if got := inventory.NewMapping(config.Entities{}).Preset; got != "prometheus" {
		t.Errorf("default preset = %s", got)
	}
	for _, name := range config.PresetNames {
		if _, ok := inventory.Presets[name]; !ok {
			t.Errorf("config names preset %s that inventory lacks", name)
		}
	}
}

func TestDiscover(t *testing.T) {
	lokiSrv := httptest.NewServer(&testutil.FakeLoki{Streams: []map[string]string{
		{"host": "web1", "compose_project": "shop", "container_name": "shop-api-1", "availability_zone": "a"},
		{"host": "web1", "unit": "sshd.service"},
		{"host": "web2.example.com", "compose_project": "shop", "container_name": "shop-db-1"},
		{"host": "web1", "stream": "orphan"},
		{"host": "web3examplecom", "unit": "sshd.service"},
	}})
	defer lokiSrv.Close()
	promSrv := httptest.NewServer(&testutil.FakeProm{Series: []map[string]string{
		{"__name__": "up", "host": "web1", "job": "node", "instance": "web1:9100", "availability_zone": "a"},
		{"__name__": "container_cpu_usage_seconds_total", "host": "web1", "compose_project": "shop", "container_name": "shop-api-1"},
		{"__name__": "container_cpu_usage_seconds_total", "host": "web2", "compose_project": "shop", "container_name": "shop-db-1"},
		{"__name__": "up", "host": "web3.example.com", "job": "node", "instance": "web3.example.com:9100"},
	}})
	defer promSrv.Close()
	tempoSrv := httptest.NewServer(&testutil.FakeTempo{Services: []string{"shop-api-1", "checkout"}})
	defer tempoSrv.Close()

	mk := func(name, url string) *conn.Endpoint {
		ep, err := conn.New(name, url, pconfig.DefaultHTTPClientConfig, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return ep
	}
	src, err := inventory.NewSources(&conn.Endpoints{Loki: mk("loki", lokiSrv.URL), Prometheus: mk("prometheus", promSrv.URL), Tempo: mk("tempo", tempoSrv.URL)})
	if err != nil {
		t.Fatal(err)
	}
	d, err := inventory.Discover(context.Background(), src, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if d.Preset != "compose" || !slices.Equal(d.PartitionLabels, []string{"availability_zone"}) {
		t.Errorf("preset = %s, partitions = %v", d.Preset, d.PartitionLabels)
	}
	var out bytes.Buffer
	_ = d.Report.WriteText(&out)
	_ = d.WriteEntities(&out)
	_ = d.WriteConfig(&out)
	t.Log("\n" + out.String())
	for _, want := range []string{
		"loki     host=web1/compose_project=shop/container_name=shop-api-1",
		"loki     host=web1/unit=sshd.service",
		"metrics  host=web1/job=node",
		"traces   service.name=checkout",
		`"web2.example.com" in logs looks like "web2" in metrics`,
		`"web3examplecom" in logs looks like "web3.example.com" in metrics`,
		"services in traces only: checkout",
		`unplaced      1 series or streams have no group or workload label, such as {host="web1", stream="orphan"}`,
		"preset: compose    # compose_project, container_name, host labels found",
		"partition_labels: [availability_zone]",
		"#   loki: { workload: [container_name,",
		"metrics  host=web1/job=node",
		"3 sources checked: 0 failed, 3 warnings",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q", want)
		}
	}
}
