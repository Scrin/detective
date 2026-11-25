// Package memlimit sets Go's soft memory limit from the memory Detective is given, so the collector runs harder as
// the heap nears it rather than letting the heap grow to twice what's live: GOMEMLIMIT when it's set; otherwise 90%
// of the container's limit; otherwise 90% of the machine's memory. A soft limit never refuses memory: below it nothing
// changes, near it the collector spends more CPU, and when what's live outgrows it the heap passes it anyway.
package memlimit

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
)

// Where a limit came from.
const (
	FromEnv       = "GOMEMLIMIT"
	FromContainer = "container"
	FromMachine   = "machine"
	FromNone      = "none" // nothing to go by: no limit
)

// Sources are every source, for a metric's labels.
var Sources = []string{FromEnv, FromContainer, FromMachine, FromNone}

// Limit is the soft memory limit and where it came from; Bytes is 0 without one.
type Limit struct {
	Bytes  int64
	Source string
}

// share is the part of the memory given that the limit takes: the rest is for memory Go doesn't count, or hasn't
// returned yet.
const share = 0.9

var (
	mu  sync.Mutex
	set = Limit{Source: FromNone}
)

// Set sets the limit, once at start, and returns it.
func Set() Limit {
	mu.Lock()
	defer mu.Unlock()
	if os.Getenv("GOMEMLIMIT") != "" {
		// Go read it at start; reading the limit back without changing it gives what it parsed.
		set = Limit{Bytes: debug.SetMemoryLimit(-1), Source: FromEnv}
		return set
	}
	given, source := find("/")
	if given <= 0 {
		set = Limit{Source: FromNone}
		return set
	}
	set = Limit{Bytes: int64(share * float64(given)), Source: source}
	debug.SetMemoryLimit(set.Bytes)
	return set
}

// Current returns the limit Set set.
func Current() Limit {
	mu.Lock()
	defer mu.Unlock()
	return set
}

// find returns the memory given, in bytes, under the file system root: the container's limit, the lowest of its
// control group's and its parents', when it's below the machine's memory; otherwise the machine's. It returns 0
// when it finds neither.
func find(root string) (int64, string) {
	machine := meminfo(path.Join(root, "proc/meminfo"))
	container := cgroupLimit(root)
	switch {
	case container > 0 && (machine <= 0 || container < machine):
		return container, FromContainer
	case machine > 0:
		return machine, FromMachine
	}
	return 0, FromNone
}

// cgroupLimit returns the lowest memory limit of the process's control group and its parents, under cgroup v2 or v1;
// 0 for none.
func cgroupLimit(root string) int64 {
	b, err := os.ReadFile(path.Join(root, "proc/self/cgroup"))
	if err != nil {
		return 0
	}
	lowest := int64(0)
	consider := func(v int64) {
		if v > 0 && (lowest == 0 || v < lowest) {
			lowest = v
		}
	}
	for line := range strings.Lines(string(b)) {
		// hierarchy-ID:controllers:path; v2's is 0::path.
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			for _, dir := range upward(parts[2]) {
				consider(limitFile(path.Join(root, "sys/fs/cgroup", dir, "memory.max")))
			}
		case hasController(parts[1], "memory"):
			for _, dir := range upward(parts[2]) {
				consider(limitFile(path.Join(root, "sys/fs/cgroup/memory", dir, "memory.limit_in_bytes")))
			}
		}
	}
	return lowest
}

// upward returns dir and each of its parents, to /: a container sees its own control group at /, the host the
// group's whole path.
func upward(dir string) []string {
	dir = path.Clean("/" + dir)
	out := []string{dir}
	for dir != "/" {
		dir = path.Dir(dir)
		out = append(out, dir)
	}
	return out
}

func hasController(list, name string) bool {
	for c := range strings.SplitSeq(list, ",") {
		if c == name {
			return true
		}
	}
	return false
}

// limitFile reads a control group's memory limit: a number of bytes, or "max" for none (v2). v1 says none with a
// number near the largest there is, and a limit past 2^60 bytes is none in any case.
func limitFile(name string) int64 {
	b, err := os.ReadFile(name)
	if err != nil {
		return 0
	}
	v, err := strconv.ParseInt(string(bytes.TrimSpace(b)), 10, 64)
	if err != nil || v <= 0 || v >= 1<<60 {
		return 0
	}
	return v
}

// meminfo reads the machine's memory from /proc/meminfo's MemTotal, in kB; 0 when it can't.
func meminfo(name string) int64 {
	f, err := os.Open(name)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	var total int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil && kb > 0 && kb <= math.MaxInt64/1024 {
				total = kb * 1024
			}
			break
		}
	}
	if sc.Err() != nil {
		return 0
	}
	return total
}
