package check

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/tracing/otlp"
)

// tracingProbe sends an export with no spans, which an OTLP/HTTP endpoint takes without storing anything.
var tracingProbe = apiProbe{
	api: "an OTLP/HTTP endpoint", method: http.MethodPost, contentType: "application/x-protobuf", body: otlp.Empty(),
	parse: func(body []byte) (string, error) {
		if strings.HasPrefix(strings.TrimSpace(string(body)), "<") {
			return "", errors.New("an HTML page")
		}
		return "took an empty export", nil
	},
	pathHint: func(base *url.URL) string {
		return "OTLP/HTTP takes traces at /v1/traces under the endpoint: Tempo's and a collector's OTLP HTTP receiver listen on port 4318 by default"
	},
}

// checkTracing checks the endpoint traces go to, from the tracing section or the OTEL_* variables.
func (c *Checker) checkTracing(ctx context.Context) *report.Section {
	s, err := otlp.Resolve(c.cfg, c.getenv())
	if err != nil {
		res := &report.Section{Name: otlp.Name}
		res.Add(report.Item{Name: stepConfig, Status: report.Fail, Detail: err.Error()})
		return res
	}
	if s == nil {
		return nil
	}
	res := &report.Section{Name: otlp.Name, URL: s.URL}
	ep, err := otlp.Endpoint(s)
	if err != nil {
		buildFailed(res, err)
		return res
	}
	if _, ok := c.connect(ctx, res, ep, tracingProbe); !ok {
		return res
	}
	from := "the tracing section"
	if s.FromEnv {
		from = "the OTEL_* variables"
	}
	res.AddCap(report.Item{Name: "settings", Status: report.Info, Detail: fmt.Sprintf(
		"from %s: sampling %v, evaluations %v, trace context sent to the backends: %t, LLM messages on spans: %t",
		from, s.Sampling, s.EvaluationSampling, s.Propagate, s.CaptureLLMContent)})
	return res
}
