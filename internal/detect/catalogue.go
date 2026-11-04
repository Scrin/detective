package detect

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
)

//go:embed catalogue.yaml
var catalogueYAML []byte

// Catalogue returns the shipped signals.
func Catalogue() []config.Signal {
	signals, err := config.ParseSignals(catalogueYAML)
	if err != nil {
		panic("detect: the shipped catalogue is invalid: " + err.Error())
	}
	return signals
}

// Signals returns the catalogue with disabled signals removed and custom signals added; a custom signal with a
// catalogue signal's name replaces it. Unknown names in disable are an error, because they're usually typos.
func Signals(custom []config.Signal, disable []string) ([]config.Signal, error) {
	out := Catalogue()
	for _, d := range disable {
		i := slices.IndexFunc(out, func(s config.Signal) bool { return s.Name == d })
		if i < 0 {
			return nil, fmt.Errorf("detect.disable: no catalogue signal is called %q", d)
		}
		out = slices.Delete(out, i, i+1)
	}
	for _, c := range custom {
		if i := slices.IndexFunc(out, func(s config.Signal) bool { return s.Name == c.Name }); i >= 0 {
			out[i] = c
		} else {
			out = append(out, c)
		}
	}
	return out, nil
}

// expand fills in a signal's {{by}} and {{window}} placeholders.
func expand(promql string, by []string, window time.Duration) string {
	q := strings.ReplaceAll(promql, "{{by}}", strings.Join(by, ", "))
	return strings.ReplaceAll(q, "{{window}}", promDuration(window))
}

// promDuration writes d the way PromQL reads it, such as 4m or 90s.
func promDuration(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	default:
		return fmt.Sprintf("%ds", d/time.Second)
	}
}
