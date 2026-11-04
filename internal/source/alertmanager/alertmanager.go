// Package alertmanager is a thin client for the Alertmanager v2 API. Its generated client is more than the few calls needed.
package alertmanager

import (
	"context"

	"github.com/Scrin/detective/internal/conn"
)

// Client talks to one Alertmanager.
type Client struct {
	ep *conn.Endpoint
}

// New returns a client for the Alertmanager at ep.
func New(ep *conn.Endpoint) *Client { return &Client{ep: ep} }

// Status is Alertmanager's status: version, cluster state and the loaded configuration.
type Status struct {
	Cluster struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Peers  []struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"peers"`
	} `json:"cluster"`
	Config struct {
		// Original is the configuration file as loaded, with secrets masked by Alertmanager.
		Original string `json:"original"`
	} `json:"config"`
	VersionInfo struct {
		Version string `json:"version"`
	} `json:"versionInfo"`
	Uptime string `json:"uptime"`
}

// Status returns the Alertmanager's status.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.ep.GetJSON(ctx, "/api/v2/status", nil, &s)
	return s, err
}
