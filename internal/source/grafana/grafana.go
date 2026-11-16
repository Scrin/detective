// Package grafana is a thin client for the parts of the Grafana HTTP API Detective uses.
package grafana

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/Scrin/detective/internal/conn"
)

// Client talks to Grafana.
type Client struct {
	ep *conn.Endpoint
}

// New returns a client for the Grafana at ep.
func New(ep *conn.Endpoint) *Client { return &Client{ep: ep} }

// Health is Grafana's unauthenticated health report.
type Health struct {
	Database string `json:"database"`
	Version  string `json:"version"`
}

// Health returns Grafana's version. It needs no authentication.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var h Health
	err := c.ep.GetJSON(ctx, "/api/health", nil, &h)
	return h, err
}

// Org is a Grafana organisation.
type Org struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// CurrentOrg returns the org the credential acts in.
func (c *Client) CurrentOrg(ctx context.Context) (Org, error) {
	var o Org
	err := c.ep.GetJSON(ctx, "/api/org", nil, &o)
	return o, err
}

// Datasource is a configured Grafana datasource.
type Datasource struct {
	UID    string `json:"uid"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	URL    string `json:"url"`
	Access string `json:"access"`
}

// Datasources lists the org's datasources. It needs datasources:read.
func (c *Client) Datasources(ctx context.Context) ([]Datasource, error) {
	var ds []Datasource
	err := c.ep.GetJSON(ctx, "/api/datasources", nil, &ds)
	return ds, err
}

// Datasource returns the datasource with uid.
func (c *Client) Datasource(ctx context.Context, uid string) (Datasource, error) {
	var ds Datasource
	err := c.ep.GetJSON(ctx, "/api/datasources/uid/"+url.PathEscape(uid), nil, &ds)
	return ds, err
}

// Permissions returns the credential's permissions in the current org, as action → scopes.
func (c *Client) Permissions(ctx context.Context) (map[string][]string, error) {
	var p map[string][]string
	err := c.ep.GetJSON(ctx, "/api/access-control/user/permissions", nil, &p)
	return p, err
}

// Annotation is a Grafana annotation. Times are Unix milliseconds.
type Annotation struct {
	ID      int64    `json:"id"`
	Time    int64    `json:"time"`
	TimeEnd int64    `json:"timeEnd"`
	Text    string   `json:"text"`
	Tags    []string `json:"tags"`
}

// Annotations returns up to limit annotations between from and to, in the credential's org.
func (c *Client) Annotations(ctx context.Context, from, to time.Time, limit int) ([]Annotation, error) {
	q := url.Values{}
	q.Set("from", strconv.FormatInt(from.UnixMilli(), 10))
	q.Set("to", strconv.FormatInt(to.UnixMilli(), 10))
	q.Set("limit", strconv.Itoa(limit))
	q.Set("type", "annotation")
	var out []Annotation
	err := c.ep.GetJSON(ctx, "/api/annotations", q, &out)
	return out, err
}

// DashboardURL returns the path of the dashboard with uid, such as /d/detective/detective, as Grafana links it
// under its root. It needs dashboards:read on the dashboard.
func (c *Client) DashboardURL(ctx context.Context, uid string) (string, error) {
	var d struct {
		Meta struct {
			URL string `json:"url"`
		} `json:"meta"`
	}
	err := c.ep.GetJSON(ctx, "/api/dashboards/uid/"+url.PathEscape(uid), nil, &d)
	return d.Meta.URL, err
}
