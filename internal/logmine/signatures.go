package logmine

import (
	"regexp"
	"slices"
	"strings"
)

// Signature is a curated pattern for a log line that means trouble whatever its rate, so it skips baselines and
// goes straight to a signal.
type Signature struct {
	Name        string
	Description string
	// Critical means a hit justifies critical severity on its own.
	Critical bool
	// Fault means a hit is a failure in itself, whatever came after it: a process killed, a write refused, a disk or
	// the kernel failing. A candidate with one that's judged an anomaly is at least a warning, though what failed
	// may have restarted.
	Fault bool
	// HostWide means the hit is about the whole host, whichever program's log reported it.
	HostWide bool
	// hints are lower-case words one of which every match contains, so most lines skip the regexp.
	hints []string
	re    *regexp.Regexp
}

// Signatures are matched against raw lines, case-insensitively. They're deliberately narrow: a false hit costs
// more trust than a miss, which the template and volume detectors may still catch.
var Signatures = []Signature{
	{
		Name: "disk_full", hints: []string{"no space left", "quota exceeded", "enospc"}, Description: "a write failed because a disk is full", Critical: true, Fault: true, HostWide: true,
		re: regexp.MustCompile(`(?i)no space left on device|disk quota exceeded|(?-i:\bENOSPC\b)`),
	},
	{
		Name: "io_error", hints: []string{"i/o error", "ata", "nvme"}, Description: "the kernel reported a disk I/O error", Critical: true, Fault: true, HostWide: true,
		re: regexp.MustCompile(`(?i)blk_update_request: (I/O|critical medium) error|Buffer I/O error on dev|\bI/O error, dev \w+|ata\d+(\.\d+)?: (failed command|exception Emask)|nvme\d+n?\d*: (I/O \d+ QID|controller is down|Abort status)`),
	},
	{
		Name: "filesystem_error", hints: []string{"ext4-fs", "xfs", "btrfs", "read-only", "erofs"}, Description: "a filesystem reported corruption or went read-only", Critical: true, Fault: true, HostWide: true,
		re: regexp.MustCompile(`(?i)EXT4-fs error|XFS \(\S+\): (Corruption|metadata I/O error)|BTRFS (error|critical)|remounting filesystem read-only|Read-only file system|(?-i:\bEROFS\b)`),
	},
	{
		Name: "oom_kill", hints: []string{"out of memory", "oom"}, Description: "the OOM killer ended a process", Fault: true, HostWide: true,
		re: regexp.MustCompile(`(?i)out of memory: Kill(ed)? process \d+|invoked oom-killer: gfp_mask|oom-kill:constraint=|\bOOMKilled\b`),
	},
	{
		Name: "segfault", hints: []string{"segfault", "sigsegv", "segv", "protection fault"}, Description: "a process crashed with a memory fault",
		re: regexp.MustCompile(`(?i)\bsegfault at [0-9a-f]+|\bSIGSEGV\b|signal 11 \(SEGV\)|general protection fault`),
	},
	{
		Name: "tls_expired", hints: []string{"expired"}, Description: "a TLS certificate has expired",
		re: regexp.MustCompile(`(?i)x509: certificate has expired|certificate (has )?expired|CERTIFICATE_VERIFY_FAILED.{0,80}expired`),
	},
	{
		Name: "log_suppression", hints: []string{"suppressed", "rate", "journal"}, Description: "the logging pipeline is dropping messages", HostWide: true,
		re: regexp.MustCompile(`(?i)Suppressed \d+ messages from|rate.?limit(ed|ing)? \d+ (messages|log lines)|journal(d)? .{0,40}(dropped|discarded) \d+`),
	},
	{
		Name: "too_many_open_files", hints: []string{"too many open files", "emfile"}, Description: "a process ran out of file descriptors",
		re: regexp.MustCompile(`(?i)too many open files|(?-i:\bEMFILE\b)`),
	},
	{
		Name: "hung_task", hints: []string{"blocked for more than", "hung_task"}, Description: "the kernel saw a task blocked for a long time", HostWide: true,
		re: regexp.MustCompile(`(?i)task \S+ blocked for more than \d+ seconds|hung_task_timeout_secs`),
	},
	{
		Name: "kernel_panic", hints: []string{"kernel panic", "bug"}, Description: "the kernel panicked or hit a bug", Critical: true, Fault: true, HostWide: true,
		re: regexp.MustCompile(`(?i)Kernel panic - not syncing|\bkernel BUG at\b|\bBUG: (unable to handle|soft lockup)`),
	},
}

// Fault reports whether the signature called name is a failure in itself.
func Fault(name string) bool {
	return slices.ContainsFunc(Signatures, func(s Signature) bool { return s.Name == name && s.Fault })
}

// MatchSignatures returns the signatures raw matches.
func MatchSignatures(raw string) []*Signature {
	var out []*Signature
	lower := strings.ToLower(raw)
	for i := range Signatures {
		s := &Signatures[i]
		if slices.ContainsFunc(s.hints, func(h string) bool { return strings.Contains(lower, h) }) && s.re.MatchString(raw) {
			out = append(out, s)
		}
	}
	return out
}
