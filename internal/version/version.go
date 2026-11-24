// Package version reports the build version of the binary.
package version

import (
	"runtime/debug"
	"strings"
	"sync/atomic"
)

// Set at build time with -ldflags "-X github.com/Scrin/detective/internal/version.Version=v1.2.3 -X ...Revision=abc123".
var (
	Version  = ""
	Revision = ""
)

// String returns the version, falling back to Go module and VCS build info for builds without ldflags.
func String() string {
	v, rev := Version, Revision
	if info, ok := debug.ReadBuildInfo(); ok {
		if v == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			v = info.Main.Version
		}
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && rev == "" {
				rev = s.Value
			}
		}
	}
	if v == "" {
		v = "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if rev != "" && !strings.Contains(v, rev) {
		return v + " (" + rev + ")"
	}
	return v
}

// Product is Detective and its version, as a product token: detective/v1.2.3.
func Product() string {
	v := Version
	if v == "" {
		v = "dev"
	}
	return "detective/" + v
}

var command atomic.Pointer[string]

// SetCommand records the subcommand this process runs, such as run or backtest, for UserAgent. Call it before the
// first connection.
func SetCommand(name string) { command.Store(&name) }

// UserAgent is sent on every outbound request: the product, and the subcommand when one is set, so the logs of what
// Detective queries tell a backtest's load from the live loop's: detective/v1.2.3 backtest.
func UserAgent() string {
	if c := command.Load(); c != nil && *c != "" {
		return Product() + " " + *c
	}
	return Product()
}
