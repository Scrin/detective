package config_test

import (
	"os"
	"reflect"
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
