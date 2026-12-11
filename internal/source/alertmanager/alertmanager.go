// Package alertmanager is a thin client for the Alertmanager v2 API. Its generated client is more than the few calls needed.
package alertmanager

import (
	"context"
	"net/http"
	"time"

	"github.com/Scrin/detective/internal/conn"
)

// Client talks to one Alertmanager.
type Client struct {
	ep *conn.Endpoint
}

// New returns a client for the Alertmanager at ep.
func New(ep *conn.Endpoint) *Client { return &Client{ep: ep} }

// Name names the Alertmanager as the config does, such as alertmanager[1], for logs.
func (c *Client) Name() string { return c.ep.Name }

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

// Alert is an alert as Alertmanager's v2 API reads and takes it.
type Alert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	StartsAt     time.Time         `json:"startsAt,omitzero"`
	EndsAt       time.Time         `json:"endsAt,omitzero"`
	GeneratorURL string            `json:"generatorURL,omitempty"`
	// Fingerprint is set on alerts read back: Alertmanager's hash of the labels, as its webhook sends it too.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Status is set on alerts read back: active, suppressed or unprocessed, and what silences them.
	Status *AlertStatus `json:"status,omitempty"`
}

// AlertStatus is an alert's state in Alertmanager.
type AlertStatus struct {
	State       string   `json:"state"`
	SilencedBy  []string `json:"silencedBy"`
	InhibitedBy []string `json:"inhibitedBy"`
}

// Alerts returns the alerts Alertmanager holds now, active and silenced alike.
func (c *Client) Alerts(ctx context.Context) ([]Alert, error) {
	var as []Alert
	err := c.ep.GetJSON(ctx, "/api/v2/alerts", nil, &as)
	return as, err
}

// Silence is a silence and the alerts it matches.
type Silence struct {
	ID       string    `json:"id"`
	Matchers []Matcher `json:"matchers"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Comment  string    `json:"comment"`
	Status   struct {
		State string `json:"state"`
	} `json:"status"`
}

// Matcher is one label matcher of a silence.
type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual *bool  `json:"isEqual,omitempty"`
}

// Silences returns the silences, including expired ones Alertmanager still keeps.
func (c *Client) Silences(ctx context.Context) ([]Silence, error) {
	var ss []Silence
	err := c.ep.GetJSON(ctx, "/api/v2/silences", nil, &ss)
	return ss, err
}

// Post sends alerts, as Prometheus does: an alert stays firing while it's sent again before its endsAt.
func (c *Client) Post(ctx context.Context, alerts []Alert) error {
	return c.ep.DoJSON(ctx, http.MethodPost, "/api/v2/alerts", nil, alerts, nil)
}
