package conn

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Scrin/detective/internal/config"
)

// Source names, as used in config and reports.
const (
	Loki               = "loki"
	Prometheus         = "prometheus"
	Tempo              = "tempo"
	Grafana            = "grafana"
	GrafanaAnnotations = "grafana annotations"
	LLM                = "llm"
)

// Endpoints are all configured backends. Unconfigured ones are nil.
type Endpoints struct {
	Loki       *Endpoint
	Prometheus *Endpoint
	Tempo      *Endpoint
	Grafana    *Endpoint
	// GrafanaAnnotations writes annotations. It is Grafana itself unless a separate credential is configured.
	GrafanaAnnotations *Endpoint
	Alertmanagers      []*Endpoint
}

// Build creates an Endpoint for every configured backend. Endpoints that fail to build are left nil
// and their errors are joined into the returned error.
func Build(cfg *config.Config) (*Endpoints, error) {
	var (
		eps  Endpoints
		errs []error
	)
	if g := cfg.Sources.Grafana; g != nil {
		ep, err := NewGrafana(g)
		errs = append(errs, err)
		eps.Grafana = ep
		ep, err = NewGrafanaAnnotations(g)
		errs = append(errs, err)
		eps.GrafanaAnnotations = ep
	}
	for name, dst := range map[string]**Endpoint{Loki: &eps.Loki, Prometheus: &eps.Prometheus, Tempo: &eps.Tempo} {
		s := sourceConfig(cfg, name)
		if s == nil {
			continue
		}
		ep, err := NewSource(name, s, eps.Grafana)
		errs = append(errs, err)
		*dst = ep
	}
	for i := range cfg.Alertmanagers {
		ep, err := NewAlertmanager(i, &cfg.Alertmanagers[i])
		errs = append(errs, err)
		if ep != nil {
			eps.Alertmanagers = append(eps.Alertmanagers, ep)
		}
	}
	return &eps, errors.Join(errs...)
}

func sourceConfig(cfg *config.Config, name string) *config.Source {
	switch name {
	case Loki:
		return cfg.Sources.Loki
	case Prometheus:
		return cfg.Sources.Prometheus
	case Tempo:
		return cfg.Sources.Tempo
	}
	return nil
}

// NewSource builds the endpoint for a source, through grafana when the source is configured that way.
func NewSource(name string, s *config.Source, grafana *Endpoint) (*Endpoint, error) {
	if s.ViaGrafana() {
		if grafana == nil {
			return nil, fmt.Errorf("%s: Grafana is not available for the datasource proxy", name)
		}
		return ViaGrafana(name, grafana, s.GrafanaDatasourceUID), nil
	}
	return New(name, s.URL, s.HTTPConfig, time.Duration(s.Timeout))
}

// NewGrafana builds the read-only Grafana endpoint.
func NewGrafana(g *config.Grafana) (*Endpoint, error) {
	return New(Grafana, g.URL, g.HTTPConfig, time.Duration(g.Timeout), orgHeader(g))
}

// NewGrafanaAnnotations builds the endpoint that writes annotations.
func NewGrafanaAnnotations(g *config.Grafana) (*Endpoint, error) {
	hc := g.HTTPConfig
	if g.AnnotationsHTTPConfig != nil {
		hc = *g.AnnotationsHTTPConfig
	}
	return New(GrafanaAnnotations, g.URL, hc, time.Duration(g.Timeout), orgHeader(g))
}

// orgHeader selects the configured org. Service-account tokens belong to one org; Grafana rejects
// a token used with another org's ID, which `detective check` reports.
func orgHeader(g *config.Grafana) Option {
	return WithHeader("X-Grafana-Org-Id", strconv.FormatInt(g.OrgID, 10))
}

// NewAlertmanager builds the endpoint for the i-th configured Alertmanager.
func NewAlertmanager(i int, a *config.Alertmanager) (*Endpoint, error) {
	return New(AlertmanagerName(i), a.URL, a.HTTPConfig, time.Duration(a.Timeout))
}

// AlertmanagerName names the i-th configured Alertmanager.
func AlertmanagerName(i int) string { return fmt.Sprintf("alertmanager[%d]", i) }
