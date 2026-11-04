package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
)

func modelsProbe() apiProbe {
	return apiProbe{
		api:  "an OpenAI-compatible API",
		path: "/models",
		parse: func(b []byte) (string, error) {
			ids, err := parseModels(b)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("OpenAI-compatible API offering %d models", len(ids)), nil
		},
		pathHint: func(*url.URL) string {
			return "base_url should end where /models and /chat/completions are served, such as https://host/v1 or https://host/api/v1"
		},
	}
}

func parseModels(b []byte) ([]string, error) {
	var r struct {
		Data *[]struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.Data == nil {
		return nil, errors.New("not an OpenAI models response")
	}
	ids := make([]string, 0, len(*r.Data))
	for _, m := range *r.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func (c *Checker) checkLLM(ctx context.Context, l *config.LLM) *report.Section {
	res := &report.Section{Name: conn.LLM, URL: l.BaseURL}
	ep, err := conn.New(conn.LLM, l.BaseURL, l.HTTPConfig, time.Duration(l.Timeout))
	if err != nil {
		buildFailed(res, err)
		return res
	}
	body, ok := c.connect(ctx, res, ep, modelsProbe())
	if !ok {
		return res
	}
	offered, _ := parseModels(body)
	for _, m := range l.Models() {
		if slices.Contains(offered, m) {
			res.AddCap(report.Item{Name: "model", Status: report.OK, Detail: m + " is offered"})
			continue
		}
		shown := offered
		if len(shown) > 10 {
			shown = shown[:10]
		}
		res.AddCap(report.Item{
			Name: "model", Status: report.Fail, Detail: m + " isn't offered by this endpoint",
			Hint: "offered: " + strings.Join(shown, ", "),
		})
	}
	res.AddCap(report.Item{
		Name: "probe", Status: report.Info,
		Detail: "listing models doesn't prove the API key works everywhere; `detective probe` sends real requests and tests tools, structured output and thinking",
	})
	return res
}
