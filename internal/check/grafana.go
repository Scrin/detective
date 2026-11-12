package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/links"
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

// checkDatasources finds the Grafana datasource each source's links open in, as run and serve do, and checks the
// UIDs the configuration names in the API's org.
func (c *Checker) checkDatasources(ctx context.Context, res *report.Section, ep *conn.Endpoint) {
	g := c.cfg.Sources.Grafana
	cl := grafana.New(ep)
	ctx, cancel := timeout(ctx)
	defer cancel()
	res.AddCap(report.Item{Name: "links", Status: report.Info, Detail: fmt.Sprintf("open in %s, org %d", g.LinksURL(), g.LinksOrgID())})
	for _, o := range links.Find(ctx, c.cfg, cl) {
		res.AddCap(datasourceItem(ctx, cl, g, o))
	}
}

func datasourceItem(ctx context.Context, cl *grafana.Client, g *config.Grafana, o links.Outcome) report.Item {
	name := o.Source
	it := report.Item{Name: "datasource"}
	switch d := o.Datasource; {
	case d != nil && d.From == links.FromProxy:
		it.Status, it.Detail = report.OK, name+": "+d.UID+" (the proxied datasource)"
	case d != nil && d.From == links.FromURL:
		it.Status, it.Detail = report.OK, fmt.Sprintf("%s: %s (%s, matched by URL)", name, d.UID, d.Name)
	case d != nil && g.LinksOrgID() != g.OrgID:
		it.Status = report.Info
		it.Detail = fmt.Sprintf("%s: %s (from %s, in org %d; not checked, as the API's token can't see that org)", name, d.UID, d.From, g.LinksOrgID())
	case d != nil:
		ds, err := cl.Datasource(ctx, d.UID)
		switch {
		case conn.StatusCode(err) == 404:
			it.Status, it.Detail = report.Fail, fmt.Sprintf("%s: no datasource with UID %s in org %d", name, d.UID, g.OrgID)
			it.Hint = "correct sources.grafana." + d.From + "." + name
		case err != nil:
			it.Status, it.Detail = report.Warn, fmt.Sprintf("%s: can't look up UID %s: %s", name, d.UID, shortError(err))
		case !links.TypeMatches(name, ds.Type):
			it.Status, it.Detail = report.Fail, fmt.Sprintf("%s: UID %s is a %s datasource (%s)", name, d.UID, ds.Type, ds.Name)
			it.Hint = "correct sources.grafana." + d.From + "." + name
		default:
			it.Status, it.Detail = report.OK, fmt.Sprintf("%s: %s (%s, from %s)", name, d.UID, ds.Name, d.From)
		}
	case o.OtherOrg:
		it.Status, it.Detail = report.Warn, fmt.Sprintf("%s: no datasource for links in org %d", name, g.LinksOrgID())
		it.Hint = "set sources.grafana.links.datasource_uids." + name + "; the API's token can't see another org's datasources"
	case o.Err != nil:
		it.Status, it.Detail = report.Warn, fmt.Sprintf("%s: can't list datasources (%s)", name, shortError(o.Err))
		it.Hint = "set sources.grafana.datasource_uids." + name + " for Explore links"
	default:
		it.Status, it.Detail = report.Warn, fmt.Sprintf("%s: no %s datasource has the URL %s", name, name, o.URL)
		it.Hint = "if Grafana reaches it at another address, set sources.grafana.datasource_uids." + name
		var candidates []string
		for _, ds := range o.Candidates {
			candidates = append(candidates, fmt.Sprintf("%s (%s)", ds.UID, ds.URL))
		}
		if len(candidates) > 0 {
			it.Hint += "; candidates: " + strings.Join(candidates, ", ")
		}
	}
	return it
}
