package detect

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/source/grafana"
)

var markupRE = regexp.MustCompile(`<[^>]*>`)

// AnnotationChanges turns Grafana annotations, such as deploy markers, into changes that apply to every candidate.
// Annotations with any of skipTags, such as Detective's own, are left out.
func AnnotationChanges(as []grafana.Annotation, skipTags []string) []Change {
	var out []Change
	for _, a := range as {
		if slices.ContainsFunc(a.Tags, func(t string) bool { return slices.Contains(skipTags, t) }) {
			continue
		}
		text := strings.Join(strings.Fields(markupRE.ReplaceAllString(a.Text, " ")), " ")
		if len(text) > 200 {
			text = text[:200] + "…"
		}
		if len(a.Tags) > 0 {
			text += " [" + strings.Join(a.Tags, ", ") + "]"
		}
		out = append(out, Change{At: time.UnixMilli(a.Time), Kind: ChangeAnnotation, Name: "grafana_annotation", Detail: "annotation: " + text})
	}
	return out
}
