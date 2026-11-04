// Package version reports the build version of the binary.
package version

import (
	"runtime/debug"
	"strings"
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

// UserAgent is sent on every outbound request.
func UserAgent() string {
	v := Version
	if v == "" {
		v = "dev"
	}
	return "detective/" + v
}
