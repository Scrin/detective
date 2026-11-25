package memlimit

import (
	"os"
	"path/filepath"
	"testing"
)

// write makes the files of a fake file system under a new root.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const machine16G = "MemTotal:       16777216 kB\nMemFree:         1000000 kB\n"

// TestFind: the container's limit under cgroup v2 or v1, the lowest of its group's and its parents', when it's below
// the machine's memory; otherwise the machine's; nothing when there's neither.
func TestFind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  map[string]string
		bytes  int64
		source string
	}{
		{"v2 container", map[string]string{
			"proc/meminfo": machine16G, "proc/self/cgroup": "0::/\n", "sys/fs/cgroup/memory.max": "1073741824\n",
		}, 1 << 30, FromContainer},
		{"v2 no limit", map[string]string{
			"proc/meminfo": machine16G, "proc/self/cgroup": "0::/\n", "sys/fs/cgroup/memory.max": "max\n",
		}, 16 << 30, FromMachine},
		{"v2 a parent's limit, lower", map[string]string{
			"proc/meminfo": machine16G, "proc/self/cgroup": "0::/system.slice/detective.service\n",
			"sys/fs/cgroup/system.slice/detective.service/memory.max": "max\n",
			"sys/fs/cgroup/system.slice/memory.max":                   "2147483648\n",
		}, 2 << 30, FromContainer},
		{"v1 container", map[string]string{
			"proc/meminfo": machine16G, "proc/self/cgroup": "12:cpu,cpuacct:/\n9:memory:/\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes": "536870912\n",
		}, 512 << 20, FromContainer},
		{"v1 unlimited", map[string]string{
			"proc/meminfo": machine16G, "proc/self/cgroup": "9:memory:/\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes": "9223372036854771712\n",
		}, 16 << 30, FromMachine},
		{"a limit above the machine's memory", map[string]string{
			"proc/meminfo": machine16G, "proc/self/cgroup": "0::/\n", "sys/fs/cgroup/memory.max": "68719476736\n",
		}, 16 << 30, FromMachine},
		{"nothing to go by", map[string]string{}, 0, FromNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bytes, source := find(write(t, tc.files))
			if bytes != tc.bytes || source != tc.source {
				t.Errorf("%d bytes from %s, want %d from %s", bytes, source, tc.bytes, tc.source)
			}
		})
	}
}
