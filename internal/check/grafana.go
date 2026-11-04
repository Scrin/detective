package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/source/grafana"
)

var grafanaProbe = apiProbe{
	api:  "the Grafana API",
	path: "/api/org",
	parse: func(b []byte) (string, error) {
		var o grafana.Org
		if err := json.Unmarshal(b, &o); err != nil || o.ID == 0 {
			return "", errors.New("not a Grafana org response")
		}
		return fmt.Sprintf("acting in org %d (%s)", o.ID, o.Name), nil
	},
	pathHint: func(*url.URL) string {
		return "the URL should be Grafana's root URL, including its sub-path if it's served from one"
	},
}

func (c *Checker) checkGrafana(ctx context.Context, g *config.Grafana) (*report.Section, *conn.Endpoint) {
	res := &report.Section{Name: conn.Grafana, URL: g.URL}
	ep, err := conn.NewGrafana(g)
	if err != nil {
		buildFailed(res, err)
		return res, nil
	}
	body, ok := c.connect(ctx, res, ep, grafanaProbe)
	if !ok || !orgMatches(res, body, g.OrgID) {
		return res, nil
	}
	cl := grafana.New(ep)
	ctx, cancel := timeout(ctx)
	defer cancel()
	h, err := cl.Health(ctx)
	res.AddCap(versionItem("Grafana", h.Version, err))
	if g.AnnotationsHTTPConfig == nil {
		res.AddCap(annotationsItem(ctx, cl))
	}
	return res, ep
}

// checkGrafanaAnnotations checks the separate credential used to write annotations. Network and TLS are the same
// as Grafana's own connection, so only the HTTP steps run.
func (c *Checker) checkGrafanaAnnotations(ctx context.Context, g *config.Grafana) *report.Section {
	res := &report.Section{Name: conn.GrafanaAnnotations, URL: g.URL}
	ep, err := conn.NewGrafanaAnnotations(g)
	if err != nil {
		buildFailed(res, err)
		return res
	}
	body, ok := httpSteps(ctx, res, ep, grafanaProbe, &clientCert{})
	if !ok || !orgMatches(res, body, g.OrgID) {
		return res
	}
	ctx, cancel := timeout(ctx)
	defer cancel()
	res.AddCap(annotationsItem(ctx, grafana.New(ep)))
	return res
}

// orgMatches checks that the credential acts in the configured org. Service-account tokens belong to one org.
func orgMatches(res *report.Section, body []byte, want int64) bool {
	var o grafana.Org
	_ = json.Unmarshal(body, &o)
	if o.ID == want {
		return true
	}
	res.Add(report.Item{
		Name: "org", Status: report.Fail, Detail: fmt.Sprintf("the credential acts in org %d (%s), not org_id %d", o.ID, o.Name, want),
		Hint: "service-account tokens belong to one org: create the token in the configured org, or change org_id",
	})
	return false
}

// annotationsItem checks that the credential may create annotations. Grafana OSS needs Editor for that.
func annotationsItem(ctx context.Context, cl *grafana.Client) report.Item {
	perms, err := cl.Permissions(ctx)
	if err != nil {
		return report.Item{Name: "annotations", Status: report.Warn, Detail: "can't read the credential's permissions (" + shortError(err) + "); writes are verified on first use"}
	}
	if _, ok := perms["annotations:create"]; ok {
		return report.Item{Name: "annotations", Status: report.OK, Detail: "may create annotations"}
	}
	return report.Item{
		Name: "annotations", Status: report.Fail, Detail: "the credential can't create annotations",
		Hint: "use a token with the Editor role, in sources.grafana.annotations_http_config to keep the query token read-only",
	}
}

// datasourceTypes are the Grafana datasource types each source can be.
var datasourceTypes = map[string][]string{
	conn.Loki:       {"loki"},
	conn.Prometheus: {"prometheus"},
	conn.Tempo:      {"tempo"},
}

// checkDatasources finds the Grafana datasource of each source, which Explore links need.
func (c *Checker) checkDatasources(ctx context.Context, res *report.Section, ep *conn.Endpoint) {
	g := c.cfg.Sources.Grafana
	cl := grafana.New(ep)
	ctx, cancel := timeout(ctx)
	defer cancel()

	var (
		all     []grafana.Datasource
		listErr error
		listed  bool
	)
	for _, name := range []string{conn.Loki, conn.Prometheus, conn.Tempo} {
		s := sourceConfig(c.cfg, name)
		if s == nil {
			continue
		}
		if s.ViaGrafana() {
			res.AddCap(report.Item{Name: "datasource", Status: report.OK, Detail: name + ": " + s.GrafanaDatasourceUID + " (the proxied datasource)"})
			continue
		}
		if uid := g.DatasourceUIDs[name]; uid != "" {
			ds, err := cl.Datasource(ctx, uid)
			switch {
			case conn.StatusCode(err) == 404:
				res.AddCap(report.Item{Name: "datasource", Status: report.Fail, Detail: fmt.Sprintf("%s: no datasource with UID %s in org %d", name, uid, g.OrgID)})
			case err != nil:
				res.AddCap(report.Item{Name: "datasource", Status: report.Warn, Detail: fmt.Sprintf("%s: can't look up UID %s: %s", name, uid, shortError(err))})
			case !typeMatches(name, ds.Type):
				res.AddCap(report.Item{Name: "datasource", Status: report.Fail, Detail: fmt.Sprintf("%s: UID %s is a %s datasource (%s)", name, uid, ds.Type, ds.Name)})
			default:
				res.AddCap(report.Item{Name: "datasource", Status: report.OK, Detail: fmt.Sprintf("%s: %s (%s, from datasource_uids)", name, uid, ds.Name)})
			}
			continue
		}
		if !listed {
			all, listErr = cl.Datasources(ctx)
			listed = true
		}
		if listErr != nil {
			res.AddCap(report.Item{
				Name: "datasource", Status: report.Warn, Detail: fmt.Sprintf("%s: can't list datasources (%s)", name, shortError(listErr)),
				Hint: "set sources.grafana.datasource_uids." + name + " for Explore links",
			})
			continue
		}
		res.AddCap(matchDatasource(name, s.URL, all))
	}
}

func matchDatasource(name, sourceURL string, all []grafana.Datasource) report.Item {
	var candidates []string
	for _, ds := range all {
		if !typeMatches(name, ds.Type) {
			continue
		}
		if sameURL(ds.URL, sourceURL) {
			return report.Item{Name: "datasource", Status: report.OK, Detail: fmt.Sprintf("%s: %s (%s, matched by URL)", name, ds.UID, ds.Name)}
		}
		candidates = append(candidates, fmt.Sprintf("%s (%s)", ds.UID, ds.URL))
	}
	it := report.Item{
		Name: "datasource", Status: report.Warn, Detail: fmt.Sprintf("%s: no %s datasource has the URL %s", name, name, sourceURL),
		Hint: "if Grafana reaches it at another address, set sources.grafana.datasource_uids." + name,
	}
	if len(candidates) > 0 {
		it.Hint += "; candidates: " + strings.Join(candidates, ", ")
	}
	return it
}

func typeMatches(source, dsType string) bool {
	return slices.Contains(datasourceTypes[source], dsType)
}

func sameURL(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host) &&
		strings.TrimSuffix(ua.Path, "/") == strings.TrimSuffix(ub.Path, "/")
}
