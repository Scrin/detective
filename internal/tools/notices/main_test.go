package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWrite: Go itself comes first, with its licence and patents; then each module's licence and notice files under
// its name and version, other files left out; the web UI's section of an earlier file is kept, once, at the end; a
// module without a licence is an error.
func TestWrite(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	goroot := filepath.Join(dir, "go")
	for path, text := range map[string]string{
		filepath.Join(goroot, "LICENSE"): "Copyright 2009 The Go Authors.",
		filepath.Join(goroot, "PATENTS"): "Additional IP Rights Grant (Patents)",
		filepath.Join(goroot, "VERSION"): "go1.27.4",
		filepath.Join(a, "LICENSE"):      "MIT License for a\n",
		filepath.Join(a, "NOTICE"):       "a's notice\n",
		filepath.Join(a, "README.md"):    "not a licence",
		filepath.Join(b, "COPYING"):      "BSD for b",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mods := []module{{Path: "example.com/a", Version: "v1.2.3", Dir: a}, {Path: "example.com/b", Version: "v0.1.0", Dir: b}}
	earlier := "Third-party notices\n\n## Go modules\n\n### old v0\n\n" + webHeading + "\n\n### react 19\n\nMIT\n"
	var out bytes.Buffer
	gor := module{Path: "Go", Version: "go1.27.4", Dir: goroot}
	if err := write(&out, gor, mods, webSection(earlier)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"GNU General Public License, version 3 or later",
		"## Go: the standard library and runtime\n\n### Go go1.27.4\n\nLICENSE:\n\nCopyright 2009 The Go Authors.\n\nPATENTS:\n\nAdditional IP Rights Grant (Patents)\n",
		"## Go modules\n\n### example.com/a v1.2.3",
		"### example.com/a v1.2.3\n\nLICENSE:\n\nMIT License for a\n\nNOTICE:\n\na's notice\n",
		"### example.com/b v0.1.0\n\nCOPYING:\n\nBSD for b\n",
		webHeading + "\n\n### react 19\n\nMIT\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notices lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "not a licence") || strings.Contains(got, "VERSION") || strings.Contains(got, "### old v0") || strings.Count(got, webHeading) != 1 {
		t.Errorf("notices kept what they shouldn't:\n%s", got)
	}

	if err := write(&bytes.Buffer{}, gor, []module{{Path: "example.com/c", Version: "v1", Dir: t.TempDir()}}, ""); err == nil ||
		!strings.Contains(err.Error(), "example.com/c v1 has no licence file") {
		t.Errorf("a module without a licence: %v", err)
	}
}
