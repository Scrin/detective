// Package prom reads from a Prometheus-compatible query API: Mimir, Thanos, Cortex or Prometheus itself.
package prom

import (
	"context"

	"github.com/prometheus/client_golang/api"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"

	"github.com/Scrin/detective/internal/conn"
)

// Client is Prometheus's API client on Detective's connection layer.
type Client struct {
	v1.API
	ep *conn.Endpoint
}

// New returns a client for the Prometheus API at ep. A path prefix in ep's base URL, such as /prometheus, is kept.
func New(ep *conn.Endpoint) (*Client, error) {
	c, err := api.NewClient(api.Config{Address: ep.Base.String(), Client: ep.Client})
	if err != nil {
		return nil, err
	}
	return &Client{API: v1.NewAPI(c), ep: ep}, nil
}

// BuildInfo is the server's version information. Application is set by Mimir ("Grafana Mimir") and empty for
// Prometheus, whose version alone identifies it.
type BuildInfo struct {
	Application string `json:"application"`
	Version     string `json:"version"`
}

// BuildInfo returns the server's version. v1.API's Buildinfo drops the application name.
func (c *Client) BuildInfo(ctx context.Context) (BuildInfo, error) {
	var r struct {
		Data BuildInfo `json:"data"`
	}
	err := c.ep.GetJSON(ctx, "/api/v1/status/buildinfo", nil, &r)
	return r.Data, err
}
