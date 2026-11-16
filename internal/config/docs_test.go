package config_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
)

// TestReferenceDocumentsEverything fails when the configuration reference misses a key the file accepts, or a
// shipped signal, so the two can't drift apart.
func TestReferenceDocumentsEverything(t *testing.T) {
	b, err := os.ReadFile("../../docs/configuration.md")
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
			t.Errorf("docs/configuration.md doesn't describe `%s`", key)
		}
	}
	for _, s := range detect.Catalogue() {
		if !strings.Contains(doc, "| `"+s.Name+"` |") {
			t.Errorf("docs/configuration.md doesn't list the shipped signal %s", s.Name)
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

// TestMetricsDocumented fails when docs/metrics.md misses a metric Detective defines, or one of its labels, so the
// reference can't fall behind the code. It reads the definitions from the source of internal and cmd.
func TestMetricsDocumented(t *testing.T) {
	b, err := os.ReadFile("../../docs/metrics.md")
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
				t.Errorf("docs/metrics.md doesn't describe %s, defined in %s", name, path)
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
						t.Errorf("docs/metrics.md doesn't name %s's label %s", name, label)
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
