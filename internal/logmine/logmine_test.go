package logmine_test

import (
	"fmt"
	"maps"
	"testing"

	"github.com/Scrin/detective/internal/logmine"
)

func TestPrepare(t *testing.T) {
	for _, tc := range []struct{ raw, msg, level string }{
		{
			`{"level":"error","msg":"connect to 10.0.0.12:5432 failed after 3 attempts","ts":"2026-11-02T10:00:00Z"}`,
			"connect to <IP> failed after <NUM> attempts", "error",
		},
		{
			`level=warn ts=2026-11-02T10:00:00Z caller=main.go:42 msg="slow query took 1.5s" table=users`,
			"slow query took <NUM>", "warn",
		},
		{
			`2026-11-02 10:00:00 ERROR request 3f2a9c1e-77b0-4a4e-9a5c-0d6c0b6f1a2b to https://api.example.com/v1/items failed`,
			"<TS> ERROR request <UUID> to <URL> failed", "",
		},
		{`WARNING: disk /var/lib/data almost full`, "WARNING: disk <PATH> almost full", "warn"},
		// A logfmt level without a message field still counts, even when the line quotes the word error.
		{
			`level=info caller=metrics.go:237 query="{job=\"x\"} |= \"error\"" duration=1.2s`,
			`level=info caller=metrics.go:<NUM> query="{job=\"x\"} |= \"error\"" duration=<NUM>`, "info",
		},
		{`Accepted publickey for deploy from 192.0.2.7 port 51234 ssh2`, "Accepted publickey for deploy from <IP> port <NUM> ssh2", ""},
		{`commit deadbeefcafe0123 pushed by ops@example.com`, "commit <HEX> pushed by <EMAIL>", ""},
		// Short hex-looking words survive.
		{`bad cafe added`, "bad cafe added", ""},
		// NUL bytes and invalid UTF-8, which the store can't keep as text, become U+FFFD.
		{"worker \x00crashed \xff", "worker \uFFFDcrashed \uFFFD", ""},
	} {
		got := logmine.Prepare(tc.raw)
		if got.Message != tc.msg || got.Level != tc.level {
			t.Errorf("Prepare(%q)\n got %q (%q)\nwant %q (%q)", tc.raw, got.Message, got.Level, tc.msg, tc.level)
		}
	}
}

func TestDrain(t *testing.T) {
	m := logmine.New()
	add := func(raw string) (*logmine.Cluster, bool) { return m.Add(logmine.Prepare(raw).Message) }
	var first *logmine.Cluster
	for i := range 50 {
		c, isNew := add(fmt.Sprintf("user u%d logged in from 192.0.2.%d", i, i))
		if i == 0 {
			first = c
			if !isNew {
				t.Fatal("first line should start a cluster")
			}
		} else if isNew || c.ID != first.ID {
			t.Fatalf("line %d started cluster %d (%q)", i, c.ID, c.Template())
		}
	}
	if got := first.Template(); got != "user <*> logged in from <IP>" {
		t.Errorf("template = %q", got)
	}
	if first.Count != 50 {
		t.Errorf("count = %d", first.Count)
	}

	other, isNew := add("database connection lost, retrying in 5s")
	if !isNew || other.ID == first.ID {
		t.Error("a different message joined an existing cluster")
	}
	again, isNew := add("database connection lost, retrying in 10s")
	if isNew || again.ID != other.ID {
		t.Error("the same message with another number started a new cluster")
	}
	if m.Len() != 2 {
		t.Errorf("clusters = %d", m.Len())
	}
}

func TestRestore(t *testing.T) {
	// Clusters saved from one miner work in another, including ones whose path differs from their template.
	src := logmine.New()
	for _, name := range []string{"bob", "bob", "bob"} {
		src.Add(logmine.Prepare("user " + name + " logged in from 192.0.2.1").Message)
	}
	saved := src.Cluster(1)
	m := logmine.New()
	m.Restore(7, saved.Template(), saved.Path, 120)
	c, isNew := m.Add(logmine.Prepare("user bob logged in from 192.0.2.9").Message)
	if isNew || c.ID != 7 || c.Count != 121 {
		t.Errorf("restored cluster not matched: id %d new %v count %d", c.ID, isNew, c.Count)
	}
	c, _ = m.Add("something else entirely")
	if c.ID != 8 {
		t.Errorf("new cluster id = %d, want 8", c.ID)
	}
}

func TestManyFirstTokensStayBounded(t *testing.T) {
	m := logmine.New()
	for i := range 5000 {
		m.Add(fmt.Sprintf("job%c%c started ok", 'a'+i%26, 'a'+(i/26)%26))
	}
	if m.Len() > 700 {
		t.Errorf("%d clusters from one message shape", m.Len())
	}
}

func TestSignatures(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{`write /var/lib/postgresql/data/base/16384/2619: no space left on device`, "disk_full"},
		{`kernel: blk_update_request: I/O error, dev sda, sector 123456 op 0x0:(READ)`, "io_error"},
		{`kernel: EXT4-fs error (device sdb1): ext4_find_entry:1455: inode #2: comm ls: reading directory lblock 0`, "filesystem_error"},
		{`kernel: Out of memory: Killed process 4242 (java) total-vm:8123456kB`, "oom_kill"},
		{`kernel: Memory cgroup out of memory: Killed process 4242 (java) total-vm:8123456kB`, "oom_kill"},
		{`kernel: java invoked oom-killer: gfp_mask=0xcc0(GFP_KERNEL), order=0, oom_score_adj=0`, "oom_kill"},
		{`kernel: app[1234]: segfault at 0 ip 00007f sp 00007ffd error 4 in libc.so.6`, "segfault"},
		{`tls: failed to verify certificate: x509: certificate has expired or is not yet valid`, "tls_expired"},
		{`systemd-journald[312]: Suppressed 18245 messages from app.service`, "log_suppression"},
		{`accept4: too many open files; retrying in 1s`, "too_many_open_files"},
		{`kernel: INFO: task kworker/0:1:42 blocked for more than 120 seconds.`, "hung_task"},
	} {
		got := logmine.MatchSignatures(tc.line)
		if len(got) != 1 || got[0].Name != tc.want {
			names := []string{}
			for _, s := range got {
				names = append(names, s.Name)
			}
			t.Errorf("%q matched %v, want %s", tc.line, names, tc.want)
		}
	}
	for _, ok := range []string{
		`GET /api/disk-usage 200 12ms`,
		`checking certificate expiry: 41 days left`,
		`retrying I/O after timeout`,
		`level=info msg="memory usage 512MiB"`,
		`level=info msg="loading plugin" id=io.containerd.mount-handler.v1.erofs type=io.containerd.mount-handler.v1`,
		// A ruler logging the query of an alert about OOM kills.
		`level=info caller=compat.go:68 rule_name="OOM on host" query="(count_over_time({job=\"journal\"} |~ \"Out of memory: Kill process (\\\\d+)\"[5m]) > 0)" msg="evaluating rule"`,
	} {
		if got := logmine.MatchSignatures(ok); len(got) > 0 {
			t.Errorf("%q matched %s", ok, got[0].Name)
		}
	}
}

func TestFields(t *testing.T) {
	dockerd := `time="2026-11-07T22:19:53Z" level=error msg="[resolver] failed to query external DNS server" client-addr="udp:192.0.2.8:41695" question=";_matrix-fed._tcp.example.org.\tIN\t SRV" spanID=2191ed259b3a0233`
	got := logmine.Fields(dockerd)
	want := map[string]string{
		"time": "2026-11-07T22:19:53Z", "level": "error", "msg": "[resolver] failed to query external DNS server",
		"client-addr": "udp:192.0.2.8:41695", "question": ";_matrix-fed._tcp.example.org.\tIN\t SRV", "spanID": "2191ed259b3a0233",
	}
	if !maps.Equal(got, want) {
		t.Errorf("logfmt: got %q\nwant %q", got, want)
	}
	// A value with an equals sign in it stays one value.
	if got := logmine.Fields(`msg=fetch url=http://example.com/?a=b&c=d status=500`); got["url"] != "http://example.com/?a=b&c=d" || got["status"] != "500" || len(got) != 3 {
		t.Errorf("url: %q", got)
	}
	if got := logmine.Fields(`{"level":"warn","msg":"slow","took_ms":1200,"cached":false,"req":{"id":1}}`); !maps.Equal(got, map[string]string{
		"level": "warn", "msg": "slow", "took_ms": "1200", "cached": "false",
	}) {
		t.Errorf("JSON: %q", got)
	}
	for _, line := range []string{"plain text, no fields", "one=field", `{"only":"one"}`, `{broken`} {
		if got := logmine.Fields(line); got != nil {
			t.Errorf("%q: %q, want none", line, got)
		}
	}
}

// TestFault names the signatures that are failures in themselves.
func TestFault(t *testing.T) {
	for name, want := range map[string]bool{
		"oom_kill": true, "disk_full": true, "io_error": true, "filesystem_error": true, "kernel_panic": true,
		"tls_expired": false, "log_suppression": false, "segfault": false, "no_such_signature": false,
	} {
		if got := logmine.Fault(name); got != want {
			t.Errorf("Fault(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestMaskInPaths(t *testing.T) {
	const in = "GET /api/v1/orders/12345 from 192.0.2.7:4100"
	if got, want := logmine.Mask(in), "GET <PATH> from <IP>"; got != want {
		t.Errorf("Mask: %q, want %q", got, want)
	}
	if got, want := logmine.MaskInPaths(in), "GET /api/v1/orders/<NUM> from <IP>"; got != want {
		t.Errorf("MaskInPaths: %q, want %q", got, want)
	}
}
