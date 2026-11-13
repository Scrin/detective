package otlp

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/config"
)

// TracesPath is where OTLP/HTTP takes traces, under the endpoint's base URL.
const TracesPath = "/v1/traces"

// Settings are the tracing settings in effect, from the config's tracing section or the OTEL_* variables.
type Settings struct {
	// URL is where traces are posted: the endpoint with /v1/traces.
	URL        string
	HTTPConfig pconfig.HTTPClientConfig
	// Headers go with every export, from OTEL_EXPORTER_OTLP_HEADERS.
	Headers  map[string]string
	Timeout  time.Duration
	Resource map[string]string
	Gzip     bool

	Sampling           float64
	EvaluationSampling float64
	Propagate          bool
	CaptureLLMContent  bool
	// FromEnv says the settings came from the OTEL_* variables rather than the config.
	FromEnv bool
}

// Resolve returns the settings for cfg's tracing section or, without one, for the OTEL_* variables getenv reads. It
// returns nil when tracing is off.
func Resolve(cfg *config.Config, getenv func(string) string) (*Settings, error) {
	if t := cfg.Tracing; t != nil {
		return &Settings{
			URL: tracesURL(t.Endpoint), HTTPConfig: t.HTTPConfig, Timeout: time.Duration(t.Timeout), Resource: t.ResourceAttributes, Gzip: true,
			Sampling: t.Sampling, EvaluationSampling: t.EvaluationSampling, Propagate: t.Propagate, CaptureLLMContent: t.CaptureLLMContent,
		}, nil
	}
	s, err := fromEnv(getenv)
	if err != nil {
		return nil, fmt.Errorf("tracing from the OTEL_* variables: %w", err)
	}
	return s, nil
}

// tracesURL is endpoint with /v1/traces, unless it ends in it already.
func tracesURL(endpoint string) string {
	if strings.HasSuffix(strings.TrimRight(endpoint, "/"), TracesPath) {
		return strings.TrimRight(endpoint, "/")
	}
	return strings.TrimRight(endpoint, "/") + TracesPath
}

// fromEnv reads the standard OpenTelemetry variables that apply to a trace exporter over OTLP/HTTP. It returns nil
// when they name no endpoint, or turn tracing off.
func fromEnv(getenv func(string) string) (*Settings, error) {
	first := func(names ...string) string {
		for _, n := range names {
			if v := strings.TrimSpace(getenv(n)); v != "" {
				return v
			}
		}
		return ""
	}
	if strings.EqualFold(first("OTEL_SDK_DISABLED"), "true") {
		return nil, nil
	}
	switch e := first("OTEL_TRACES_EXPORTER"); e {
	case "", "otlp":
	case "none":
		return nil, nil
	default:
		return nil, fmt.Errorf("OTEL_TRACES_EXPORTER=%s: Detective exports only otlp", e)
	}
	u := first("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	if u == "" {
		if base := first("OTEL_EXPORTER_OTLP_ENDPOINT"); base != "" {
			u = tracesURL(base)
		}
	}
	if u == "" {
		return nil, nil
	}
	if pu, err := url.Parse(u); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		return nil, fmt.Errorf("the endpoint %q isn't an http or https URL", u)
	}
	if p := first("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL"); p != "" && p != "http/protobuf" {
		return nil, fmt.Errorf("protocol %s: Detective sends only http/protobuf; set OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf and use the endpoint's HTTP port", p)
	}
	s := &Settings{
		URL: u, HTTPConfig: pconfig.DefaultHTTPClientConfig, Timeout: config.DefaultTracingTimeout, Gzip: true,
		Sampling: 1, EvaluationSampling: 1, Propagate: true, FromEnv: true,
		Headers: map[string]string{}, Resource: map[string]string{},
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS"} {
		h, err := envList(getenv(name))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for k, v := range h {
			s.Headers[k] = v
		}
	}
	if v := first("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "OTEL_EXPORTER_OTLP_TIMEOUT"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			return nil, fmt.Errorf("timeout %q isn't a positive number of milliseconds", v)
		}
		s.Timeout = time.Duration(ms) * time.Millisecond
	}
	switch c := first("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "OTEL_EXPORTER_OTLP_COMPRESSION"); c {
	case "", "gzip":
	case "none":
		s.Gzip = false
	default:
		return nil, fmt.Errorf("compression %q: want gzip or none", c)
	}
	tls := &s.HTTPConfig.TLSConfig
	tls.CAFile = first("OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", "OTEL_EXPORTER_OTLP_CERTIFICATE")
	tls.CertFile = first("OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE", "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE")
	tls.KeyFile = first("OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY", "OTEL_EXPORTER_OTLP_CLIENT_KEY")
	if err := s.HTTPConfig.Validate(); err != nil {
		return nil, err
	}
	switch sampler := first("OTEL_TRACES_SAMPLER"); sampler {
	case "", "always_on", "parentbased_always_on":
	case "always_off", "parentbased_always_off":
		s.Sampling, s.EvaluationSampling = 0, 0
	case "traceidratio", "parentbased_traceidratio":
		if arg := first("OTEL_TRACES_SAMPLER_ARG"); arg != "" {
			r, err := strconv.ParseFloat(arg, 64)
			if err != nil || r < 0 || r > 1 {
				return nil, fmt.Errorf("OTEL_TRACES_SAMPLER_ARG=%s isn't a share from 0 to 1", arg)
			}
			s.Sampling, s.EvaluationSampling = r, r
		}
	default:
		return nil, fmt.Errorf("OTEL_TRACES_SAMPLER=%s: Detective takes always_on, always_off and traceidratio, parent-based or not, "+
			"and always follows a caller's decision", sampler)
	}
	attrs, err := envList(getenv("OTEL_RESOURCE_ATTRIBUTES"))
	if err != nil {
		return nil, fmt.Errorf("OTEL_RESOURCE_ATTRIBUTES: %w", err)
	}
	s.Resource = attrs
	if name := first("OTEL_SERVICE_NAME"); name != "" {
		s.Resource["service.name"] = name
	}
	if strings.EqualFold(first("OTEL_PROPAGATORS"), "none") {
		s.Propagate = false
	}
	// Message content is opt-in, as OpenTelemetry's GenAI conventions have it.
	if v := first("OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"); strings.EqualFold(v, "true") {
		s.CaptureLLMContent = true
	}
	return s, nil
}

// envList reads the k1=v1,k2=v2 lists the OTEL_* variables use, values percent-encoded.
func envList(s string) (map[string]string, error) {
	out := map[string]string{}
	for item := range strings.SplitSeq(s, ",") {
		if strings.TrimSpace(item) == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, errors.New("want key=value pairs separated by commas")
		}
		dv, err := url.PathUnescape(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = dv
	}
	return out, nil
}
