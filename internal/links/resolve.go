package links

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/source/grafana"
)

// Sources are the sources links can open, in the order reports list them.
var Sources = []string{conn.Loki, conn.Prometheus, conn.Tempo}

// How a source's datasource for links was found.
const (
	FromLinks = "links.datasource_uids"
	FromUIDs  = "datasource_uids"
	FromProxy = "the proxied datasource"
	FromURL   = "matched by URL"
)

// Datasource is the Grafana datasource one source's links open in.
type Datasource struct {
	Source string
	UID    string
	// Type is the datasource's type, such as prometheus; for a UID from the configuration, the source's name.
	Type string
	// Name is the datasource's name, when it was looked up.
	Name string
	// From says how it was found: FromLinks, FromUIDs, FromProxy or FromURL.
	From string
}

// Outcome is what Find found for one source.
type Outcome struct {
	Source string
	// Datasource is nil when the source has none for links.
	Datasource *Datasource
	// OtherOrg is set when links open in another org than the API's, which only links.datasource_uids can name.
	OtherOrg bool
	// URL is the source's URL that no datasource matched, and Candidates the datasources of its type.
	URL        string
	Candidates []grafana.Datasource
	// Err is why the datasources couldn't be listed to match the source's URL.
	Err error
}

// Find finds the datasource each source's links open in. For each source, in order: links.datasource_uids; then,
// when links open in the API's org, datasource_uids, the datasource the source is proxied through, and a
// datasource with the source's URL, which lists the org's datasources through cl. A source in neither the sources
// nor links.datasource_uids is left out.
func Find(ctx context.Context, cfg *config.Config, cl *grafana.Client) []Outcome {
	g := cfg.Sources.Grafana
	if g == nil {
		return nil
	}
	var (
		all     []grafana.Datasource
		listErr error
		listed  bool
		out     []Outcome
	)
	for _, name := range Sources {
		s := sourceConfig(cfg, name)
		o := Outcome{Source: name}
		found := func(uid, from string) {
			o.Datasource = &Datasource{Source: name, UID: uid, Type: name, From: from}
		}
		switch {
		case g.LinksDatasourceUID(name) != "":
			found(g.LinksDatasourceUID(name), FromLinks)
		case s == nil && g.DatasourceUIDs[name] == "":
			continue
		case g.LinksOrgID() != g.OrgID:
			o.OtherOrg = true
		case g.DatasourceUIDs[name] != "":
			found(g.DatasourceUIDs[name], FromUIDs)
		case s.ViaGrafana():
			found(s.GrafanaDatasourceUID, FromProxy)
		default:
			if !listed {
				all, listErr = cl.Datasources(ctx)
				listed = true
			}
			o.URL = s.URL
			if listErr != nil {
				o.Err = listErr
				break
			}
			for _, ds := range all {
				if !TypeMatches(name, ds.Type) {
					continue
				}
				if SameURL(ds.URL, s.URL) {
					o.Datasource = &Datasource{Source: name, UID: ds.UID, Type: ds.Type, Name: ds.Name, From: FromURL}
					o.Candidates = nil
					break
				}
				o.Candidates = append(o.Candidates, ds)
			}
		}
		out = append(out, o)
	}
	return out
}

// Describe says what an outcome found, for the log: such as "abc123 (matched by URL)" or why there's none.
func (o Outcome) Describe() string {
	switch {
	case o.Datasource != nil:
		return o.Datasource.UID + " (" + o.Datasource.From + ")"
	case o.OtherOrg:
		return "none: links open in another org; set sources.grafana.links.datasource_uids." + o.Source
	case o.Err != nil:
		return "none: can't list Grafana's datasources (" + o.Err.Error() + ")"
	default:
		return fmt.Sprintf("none: no %s datasource has the URL %s; set sources.grafana.datasource_uids.%s", o.Source, o.URL, o.Source)
	}
}

// datasourceTypes are the Grafana datasource types each source can be.
var datasourceTypes = map[string][]string{
	conn.Loki:       {"loki"},
	conn.Prometheus: {"prometheus"},
	conn.Tempo:      {"tempo"},
}

// TypeMatches reports whether a datasource of type dsType can be source.
func TypeMatches(source, dsType string) bool {
	return slices.Contains(datasourceTypes[source], dsType)
}

// SameURL reports whether two URLs name the same place, ignoring case in the scheme and host and a trailing slash.
func SameURL(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host) &&
		strings.TrimSuffix(ua.Path, "/") == strings.TrimSuffix(ub.Path, "/")
}

func sourceConfig(cfg *config.Config, name string) *config.Source {
	switch name {
	case conn.Loki:
		return cfg.Sources.Loki
	case conn.Prometheus:
		return cfg.Sources.Prometheus
	case conn.Tempo:
		return cfg.Sources.Tempo
	}
	return nil
}

// retryAfter is how long a Resolver waits before listing the datasources again after it failed.
const retryAfter = 5 * time.Minute

// Resolver finds the datasources when links are first needed, and again, no more than every five minutes, while
// listing them fails. It's safe for concurrent use.
type Resolver struct {
	cfg  *config.Config
	cl   *grafana.Client
	base *url.URL
	clk  clock.Clock
	log  *slog.Logger

	mu    sync.Mutex
	b     *Builder
	retry time.Time

	// dashboard is the URL of Detective's dashboard in Grafana, or "" when there's none; dashboardAt, when it was last
	// looked up.
	dashboard   string
	dashboardAt time.Time
}

// DashboardUID is the UID of the dashboard Detective ships, deploy/grafana/detective.json.
const DashboardUID = "detective"

// dashboardAgain is how long a Resolver keeps the answer to whether the dashboard exists: one imported later shows
// up within the hour.
const dashboardAgain = time.Hour

// Dashboard returns where Detective's own dashboard opens in Grafana, in the org links open in, or "" when Grafana
// has no dashboard with its UID or can't say. A nil Resolver returns "".
func (r *Resolver) Dashboard(ctx context.Context) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clk.Now()
	if !r.dashboardAt.IsZero() && now.Sub(r.dashboardAt) < dashboardAgain {
		return r.dashboard
	}
	r.dashboardAt, r.dashboard = now, ""
	path, err := r.cl.DashboardURL(ctx, DashboardUID)
	if err != nil || path == "" {
		r.log.DebugContext(ctx, "grafana dashboard", "uid", DashboardUID, "found", false, "err", err)
		return ""
	}
	u := r.base.JoinPath(path)
	u.RawQuery = url.Values{"orgId": {strconv.FormatInt(r.cfg.Sources.Grafana.LinksOrgID(), 10)}}.Encode()
	r.dashboard = u.String()
	r.log.DebugContext(ctx, "grafana dashboard", "uid", DashboardUID, "found", true)
	return r.dashboard
}

// NewResolver returns a Resolver for cfg's Grafana, or nil when there's none.
func NewResolver(cfg *config.Config, clk clock.Clock, log *slog.Logger) (*Resolver, error) {
	g := cfg.Sources.Grafana
	if g == nil {
		return nil, nil
	}
	base, err := url.Parse(g.LinksURL())
	if err != nil {
		return nil, fmt.Errorf("sources.grafana.links.url: %w", err)
	}
	ep, err := conn.NewGrafana(g)
	if err != nil {
		return nil, err
	}
	return &Resolver{cfg: cfg, cl: grafana.New(ep), base: base, clk: clk, log: logging.Or(log)}, nil
}

// Builder returns the links builder, finding the datasources first when it hasn't yet or when the last try failed
// long enough ago. A nil Resolver returns a nil Builder, which builds no links.
func (r *Resolver) Builder(ctx context.Context) *Builder {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clk.Now()
	if r.b != nil && (r.retry.IsZero() || now.Before(r.retry)) {
		return r.b
	}
	outcomes := Find(ctx, r.cfg, r.cl)
	var (
		found  []Datasource
		failed error
		attrs  = []any{"url", r.base.Redacted(), "org_id", r.cfg.Sources.Grafana.LinksOrgID()}
	)
	for _, o := range outcomes {
		if o.Datasource != nil {
			found = append(found, *o.Datasource)
		}
		if o.Err != nil {
			failed = o.Err
		}
		attrs = append(attrs, o.Source, o.Describe())
	}
	r.b = NewBuilder(r.base, r.cfg.Sources.Grafana.LinksOrgID(), found)
	r.retry = time.Time{}
	if failed != nil {
		r.retry = now.Add(retryAfter)
		r.log.WarnContext(ctx, "grafana links incomplete", append(attrs, "retry_in", retryAfter.String())...)
	} else {
		r.log.InfoContext(ctx, "grafana links", attrs...)
	}
	return r.b
}
