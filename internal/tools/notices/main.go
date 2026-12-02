// Command notices writes the third-party notices that go with Detective's binary and image: Go itself, whose standard
// library and runtime every binary carries, and each Go module built into ./cmd/detective, with their licence, notice
// and patent files, followed by the web UI's packages, which the web UI's build
// has already written to the same file (web/scripts/notices.mjs). The binary embeds the web UI, so it carries both.
//
// Run from the repository's root after `npm run build`, before `go build -tags embed`:
//
//	go run ./internal/tools/notices
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// webHeading starts the web UI's section, which the web UI's build writes and this command keeps.
const webHeading = "## The web UI's packages"

// module is one Go module built in, and where its files are.
type module struct {
	Path, Version, Dir string
}

func main() {
	out := flag.String("o", "internal/webui/dist/third-party-notices.txt", "the notices file: its web UI section is kept, the rest written")
	pkg := flag.String("pkg", "./cmd/detective", "the package whose dependencies are listed")
	flag.Parse()
	gor, err := toolchain()
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	mods, err := modules(*pkg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	old, err := os.ReadFile(*out)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	var b bytes.Buffer
	if err := write(&b, gor, mods, webSection(string(old))); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, b.Bytes(), 0o644); err != nil { //nolint:gosec // a file shipped for anyone to read
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

// toolchain is Go itself, as the go command that builds the binary has it: its version, and its root, where its
// LICENSE and PATENTS are.
func toolchain() (module, error) {
	out, err := exec.CommandContext(context.Background(), "go", "env", "GOVERSION", "GOROOT").Output()
	if err != nil {
		return module{}, fmt.Errorf("go env: %w", err)
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return module{}, fmt.Errorf("go env: want GOVERSION and GOROOT, got %q", out)
	}
	return module{Path: "Go", Version: f[0], Dir: f[1]}, nil
}

// modules lists the modules built into pkg with the embed tag, the main module left out, by path.
func modules(pkg string) ([]module, error) {
	cmd := exec.CommandContext(context.Background(), "go", "list", "-deps", "-tags", "embed", "-json=Module", pkg) //nolint:gosec // a build-time tool: pkg is its own flag
	cmd.Stderr = os.Stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	seen := map[string]module{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		var p struct {
			Module *struct {
				Path, Version, Dir string
				Main               bool
			}
		}
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		if m := p.Module; m != nil && !m.Main {
			seen[m.Path] = module{Path: m.Path, Version: m.Version, Dir: m.Dir}
		}
	}
	mods := make([]module, 0, len(seen))
	for _, m := range seen {
		mods = append(mods, m)
	}
	slices.SortFunc(mods, func(a, b module) int { return cmp.Compare(a.Path, b.Path) })
	return mods, nil
}

// webSection is the web UI's section of an earlier notices file, from its heading on; "" when there's none.
func webSection(s string) string {
	if i := strings.Index(s, webHeading); i >= 0 {
		return s[i:]
	}
	return ""
}

// noticeFile reports whether a file at a module's root holds its licence or notices.
func noticeFile(name string) bool {
	n := strings.ToUpper(name)
	for _, p := range []string{"LICENSE", "LICENCE", "COPYING", "NOTICE", "PATENTS"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// write writes the notices: a header, Go itself, its standard library and runtime, each module with its licence and
// notice files, then web, the web UI's section. One without any is an error, so a dependency whose licence can't be
// shipped is noticed.
func write(w io.Writer, gor module, mods []module, web string) error {
	fmt.Fprint(w, `Third-party notices

Detective is free software under the GNU General Public License, version 3 or later (LICENSE). It is built with the
following software, under the licences that follow each one.

## Go: the standard library and runtime

`)
	if err := entry(w, gor); err != nil {
		return err
	}
	fmt.Fprint(w, "## Go modules\n\n")
	for _, m := range mods {
		if err := entry(w, m); err != nil {
			return err
		}
	}
	if web != "" {
		fmt.Fprint(w, web)
	}
	return nil
}

// entry writes one module's heading and its licence, notice and patent files.
func entry(w io.Writer, m module) error {
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return fmt.Errorf("%s: %w", m.Path, err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && noticeFile(e.Name()) {
			files = append(files, e.Name())
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("%s %s has no licence file at its root (%s)", m.Path, m.Version, m.Dir)
	}
	slices.Sort(files)
	fmt.Fprintf(w, "### %s %s\n", m.Path, m.Version)
	for _, f := range files {
		text, err := os.ReadFile(filepath.Join(m.Dir, f))
		if err != nil {
			return fmt.Errorf("%s: %w", m.Path, err)
		}
		fmt.Fprintf(w, "\n%s:\n\n%s\n", f, strings.TrimRight(string(text), "\n"))
	}
	fmt.Fprintln(w)
	return nil
}
