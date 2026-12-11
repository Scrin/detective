package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Scrin/detective/internal/alerts"

	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

// AlertName is the alertname of every finding sent to Alertmanager.
const AlertName = alerts.FindingAlertName

var alertmanagerProbe = apiProbe{
	api:  "the Alertmanager v2 API",
	path: "/api/v2/status",
	parse: func(b []byte) (string, error) {
		var st alertmanager.Status
		if err := json.Unmarshal(b, &st); err != nil || st.VersionInfo.Version == "" && st.Cluster.Status == "" {
			return "", errors.New("not an Alertmanager status response")
		}
		d := "Alertmanager " + st.VersionInfo.Version
		if st.Cluster.Status != "" && st.Cluster.Status != "disabled" {
			d += fmt.Sprintf(", cluster %s with %d members", st.Cluster.Status, len(st.Cluster.Peers))
		}
		return d, nil
	},
	pathHint: func(*url.URL) string {
		return "include Alertmanager's route prefix, or the path prefix of a proxy in front, such as https://host/alertmanager/"
	},
}

type amStatus struct {
	result *report.Section
	status *alertmanager.Status
}

func (c *Checker) checkAlertmanager(ctx context.Context, i int, a *config.Alertmanager) (*report.Section, *alertmanager.Status) {
	res := &report.Section{Name: conn.AlertmanagerName(i), URL: a.URL}
	ep, err := conn.NewAlertmanager(i, a)
	if err != nil {
		buildFailed(res, err)
		return res, nil
	}
	body, ok := c.connect(ctx, res, ep, alertmanagerProbe)
	if !ok {
		return res, nil
	}
	var st alertmanager.Status
	_ = json.Unmarshal(body, &st)
	if st.Cluster.Status != "" && st.Cluster.Status != "ready" && st.Cluster.Status != "disabled" {
		res.AddCap(report.Item{Name: "cluster", Status: report.Warn, Detail: "cluster status is " + st.Cluster.Status})
	}
	c.routingItems(res, &st)
	return res, &st
}

// routingItems shows the receiver each severity routes to, using the configuration the Alertmanager reports.
func (c *Checker) routingItems(res *report.Section, st *alertmanager.Status) {
	n := c.cfg.Notify.Alertmanager
	rt, err := alertmanager.ParseRouting(st.Config.Original)
	if err != nil {
		res.AddCap(report.Item{Name: "routing", Status: report.Warn, Detail: "can't read the routing tree: " + err.Error()})
		return
	}
	for _, sev := range config.Severities {
		value := n.SeverityLabel(sev)
		if !sev.AtLeast(n.MinSeverity) {
			res.AddCap(report.Item{Name: "routing", Status: report.Info, Detail: fmt.Sprintf("severity=%s: not sent (below min_severity: %s)", value, n.MinSeverity)})
			continue
		}
		lset := model.LabelSet{model.AlertNameLabel: AlertName, "severity": model.LabelValue(value)}
		for k, v := range n.ExtraLabels {
			lset[model.LabelName(k)] = model.LabelValue(v)
		}
		res.AddCap(routeItem(value, rt.Route(lset)))
	}
	if c.cfg.Notify.Shadow {
		res.AddCap(report.Item{Name: "routing", Status: report.Info, Detail: "notify.shadow is on: nothing is sent until it's turned off"})
	}
}

func routeItem(severity string, dests []alertmanager.Destination) report.Item {
	it := report.Item{Name: "routing", Status: report.OK}
	var parts, problems []string
	for _, d := range dests {
		p := fmt.Sprintf("%q", d.Name)
		switch {
		case !d.Known:
			problems = append(problems, fmt.Sprintf("receiver %q isn't defined", d.Name))
		case len(d.Integrations) == 0:
			p += " (no integrations)"
			problems = append(problems, fmt.Sprintf("receiver %q has no integrations, so these findings would be dropped", d.Name))
		default:
			p += " (" + strings.Join(d.Integrations, ", ") + ")"
		}
		if len(d.MuteTimeIntervals) > 0 {
			p += ", muted during " + strings.Join(d.MuteTimeIntervals, ", ")
		}
		parts = append(parts, p)
	}
	it.Detail = fmt.Sprintf("severity=%s → %s", severity, strings.Join(parts, ", "))
	if len(problems) > 0 {
		it.Status = report.Fail
		it.Detail = fmt.Sprintf("severity=%s → %s", severity, strings.Join(problems, "; "))
		it.Hint = fmt.Sprintf("route alertname=%q to a receiver that notifies, or map severities to values the tree routes with notify.alertmanager.severity_labels", AlertName)
	}
	return it
}

// checkAlertmanagerCluster compares what the configured Alertmanagers report about their cluster.
func (c *Checker) checkAlertmanagerCluster(ams []amStatus) {
	if len(ams) == 0 {
		return
	}
	members := 0
	for _, a := range ams {
		if a.status.Cluster.Status != "" && a.status.Cluster.Status != "disabled" {
			members = max(members, len(a.status.Cluster.Peers))
		}
	}
	if configured := len(c.cfg.Alertmanagers); members > configured {
		ams[0].result.AddCap(report.Item{
			Name: "cluster", Status: report.Warn, Detail: fmt.Sprintf("the cluster has %d members and %d are configured", members, configured),
			Hint: "configure every member, as Prometheus does, so findings still arrive while one is down",
		})
	}
	for _, a := range ams[1:] {
		if a.status.Config.Original != ams[0].status.Config.Original {
			a.result.AddCap(report.Item{Name: "cluster", Status: report.Warn, Detail: "its configuration differs from " + ams[0].result.Name + "'s"})
		}
	}
}
