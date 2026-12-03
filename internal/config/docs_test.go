package config_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
)

// TestReferenceDocumentsEverything fails when the configuration reference misses a key the file accepts, or a
// shipped signal, so the two can't drift apart.
func TestReferenceDocumentsEverything(t *testing.T) {
	b, err := os.ReadFile("../../docs/technical/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, key := range yamlKeys(reflect.TypeFor[config.Config](), "") {
		// The three backends share one table.
		for _, b := range []string{"loki", "prometheus", "tempo"} {
			key = strings.Replace(key, "sources."+b+".", "sources.<backend>.", 1)
		}
		if !strings.Contains(doc, "`"+key+"`") {
			t.Errorf("docs/technical/configuration.md doesn't describe `%s`", key)
		}
	}
	for _, s := range detect.Catalogue() {
		if !strings.Contains(doc, "| `"+s.Name+"` |") {
			t.Errorf("docs/technical/configuration.md doesn't list the shipped signal %s", s.Name)
		}
	}
}

// leafTypes are documented as one key: blocks with a schema of their own, and label lists.
var leafTypes = map[string]bool{"HTTPClientConfig": true, "Levels": true, "Duration": true, "Severity": true}

// yamlKeys lists the dotted keys of t's fields, as the reference writes them: lists of blocks as `key[].field`, and
// maps and leafTypes as one key.
func yamlKeys(t reflect.Type, prefix string) []string {
	var out []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}
		key := prefix + name
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch {
		case ft.Kind() == reflect.Struct && !leafTypes[ft.Name()]:
			out = append(out, yamlKeys(ft, key+".")...)
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			out = append(out, yamlKeys(ft.Elem(), key+"[].")...)
		default:
			out = append(out, key)
		}
	}
	return out
}

// metricRE finds a metric's name where it's defined, and labelsRE the label names after it.
var (
	metricRE = regexp.MustCompile(`Name:\s*"(detective_[a-z_]+)"`)
	labelsRE = regexp.MustCompile(`\[\]string\{([^}]*)\}`)
)

// TestMetricsDocumented fails when docs/technical/metrics.md misses a metric Detective defines, or one of its labels, so the
// reference can't fall behind the code. It reads the definitions from the source of internal and cmd.
func TestMetricsDocumented(t *testing.T) {
	b, err := os.ReadFile("../../docs/technical/metrics.md")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if m := regexp.MustCompile("^\\| `(detective_[a-z_]+)` \\|").FindStringSubmatch(line); m != nil {
			rows[m[1]] = line
		}
	}
	found := 0
	walk := func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(src)
		for _, m := range metricRE.FindAllStringSubmatchIndex(text, -1) {
			name := text[m[2]:m[3]]
			found++
			row, ok := rows[name]
			if !ok {
				t.Errorf("docs/technical/metrics.md doesn't describe %s, defined in %s", name, path)
				continue
			}
			// The labels are the first []string{…} before the next metric's name.
			rest := text[m[1]:]
			if next := metricRE.FindStringIndex(rest); next != nil {
				rest = rest[:next[0]]
			}
			if l := labelsRE.FindStringSubmatch(rest); l != nil {
				for _, label := range strings.Split(l[1], ",") {
					label = strings.Trim(strings.TrimSpace(label), `"`)
					if label != "" && !strings.Contains(row, "`"+label+"`") {
						t.Errorf("docs/technical/metrics.md doesn't name %s's label %s", name, label)
					}
				}
			}
		}
		return nil
	}
	for _, dir := range []string{"../../internal", "../../cmd"} {
		if err := filepath.WalkDir(dir, walk); err != nil {
			t.Fatal(err)
		}
	}
	if found < 40 {
		t.Errorf("found %d metric definitions; the scan must have missed some", found)
	}
}

// Markdown, as the link check reads it: a link's target; a fenced code block's fence; inline code; a heading.
var (
	mdLinkRE    = regexp.MustCompile(`\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	mdFenceRE   = regexp.MustCompile("^\\s*(```|~~~)")
	mdCodeRE    = regexp.MustCompile("`[^`]*`")
	mdHeadingRE = regexp.MustCompile(`^#{1,6}\s+(.+?)\s*#*\s*$`)
)

// TestDocsLinks fails when a relative link in the repository's markdown leads to no file, or to no heading in it as
// GitHub makes a heading's anchor, so moving or renaming a page or a section can't leave links dangling.
func TestDocsLinks(t *testing.T) {
	const root = "../.."
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".scratch", "node_modules", "dist", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	anchors := map[string]map[string]bool{}
	anchorsOf := func(path string) map[string]bool {
		if a, ok := anchors[path]; ok {
			return a
		}
		a := map[string]bool{}
		seen := map[string]int{}
		for _, line := range proseLines(t, path) {
			if m := mdHeadingRE.FindStringSubmatch(line); m != nil {
				s := slug(m[1])
				if n := seen[s]; n > 0 {
					a[s+"-"+strconv.Itoa(n)] = true
				} else {
					a[s] = true
				}
				seen[s]++
			}
		}
		anchors[path] = a
		return a
	}
	checked := 0
	for _, file := range files {
		for _, line := range proseLines(t, file) {
			for _, m := range mdLinkRE.FindAllStringSubmatch(mdCodeRE.ReplaceAllString(line, ""), -1) {
				link := m[1]
				if strings.Contains(link, "://") || strings.HasPrefix(link, "mailto:") {
					continue
				}
				checked++
				target, anchor, _ := strings.Cut(link, "#")
				path := file
				if target != "" {
					path = filepath.Join(filepath.Dir(file), target)
				}
				rel, _ := filepath.Rel(root, file)
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%s: the link %s leads to no file", rel, link)
					continue
				}
				if anchor != "" && strings.HasSuffix(path, ".md") && !anchorsOf(path)[anchor] {
					t.Errorf("%s: the link %s leads to no heading", rel, link)
				}
			}
		}
	}
	if checked < 100 {
		t.Errorf("checked %d links: the walk missed the docs", checked)
	}
}

// proseLines returns a markdown file's lines outside fenced code blocks.
func proseLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	inFence := false
	for _, line := range strings.Split(string(b), "\n") {
		if mdFenceRE.MatchString(line) {
			inFence = !inFence
			continue
		}
		if !inFence {
			out = append(out, line)
		}
	}
	return out
}

// slug is a heading's anchor as GitHub makes it: lower case, spaces as hyphens, and every other character but
// letters, digits, hyphens and underscores left out.
func slug(heading string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		}
	}
	return b.String()
}
