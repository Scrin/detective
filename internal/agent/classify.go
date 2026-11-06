package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/redact"
)

//go:embed prompts/classify.md
var classifyPrompt string

// ClassifyPrompt names the classification prompt's version. Every stored class records it, so a changed prompt can
// tell its classes from an older one's.
const ClassifyPrompt = "classify/1"

// ClassifyBatch is how many templates one classification request carries.
const ClassifyBatch = 20

var classifySchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"templates": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":    map[string]any{"type": "string"},
					"class": map[string]any{"type": "string", "enum": detect.Classes},
				},
				"required":             []string{"id", "class"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"templates"},
	"additionalProperties": false,
}

// Classifier asks the LLM what class each log template is.
type Classifier struct {
	llm      Chatter
	model    string
	features config.LLMFeatures
	extra    map[string]any
	redact   *redact.Redactor
	// Log, when set, gets each batch and each class it returns at DEBUG.
	Log *slog.Logger
}

// NewClassifier returns a classifier using cfg's classification model, or its main model when there's none.
func NewClassifier(c Chatter, cfg *config.LLM, r *redact.Redactor) *Classifier {
	model := cfg.ClassifyModel
	if model == "" {
		model = cfg.Model
	}
	return &Classifier{llm: c, model: model, features: cfg.Features, extra: cfg.ClassifyExtraBody, redact: r}
}

// Model returns the model that classifies.
func (c *Classifier) Model() string { return c.model }

// Classify returns the classes of templates, by template text. A template the answer leaves out, or gives no known
// class, is left out of the result, to be asked about again.
func (c *Classifier) Classify(ctx context.Context, ts []detect.Unclassified) (map[string]string, Usage, error) {
	type item struct {
		ID       string   `json:"id"`
		Template string   `json:"template"`
		SeenIn   string   `json:"seen_in,omitempty"`
		Level    string   `json:"level,omitempty"`
		Examples []string `json:"examples,omitempty"`
	}
	items := make([]item, len(ts))
	ids := map[string]string{}
	for i, t := range ts {
		id := fmt.Sprintf("t%d", i+1)
		ids[id] = t.Template
		items[i] = item{
			ID: id, Template: c.redact.String(t.Template), SeenIn: c.redact.String(strings.Trim(t.Group+"/"+t.Workload, "/")), Level: t.Level,
			Examples: c.redact.Strings(t.Examples),
		}
	}
	body, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return nil, Usage{}, err
	}
	req := llm.Request{
		Model: c.model,
		Messages: []llm.Message{
			{Role: "system", Content: classifyPrompt},
			{Role: "user", Content: "Classify these templates:\n" + string(body)},
		},
		Extra: c.extra, Purpose: "classify",
	}
	var out struct {
		Templates []struct {
			ID    string `json:"id"`
			Class string `json:"class"`
		} `json:"templates"`
	}
	var u Usage
	if err := answer(ctx, c.llm, c.features, req, "template_classes", classifySchema, &out, &u); err != nil {
		return nil, u, err
	}
	classes := map[string]string{}
	counts := map[string]int{}
	log := logging.Or(c.Log)
	for _, a := range out.Templates {
		if t, ok := ids[a.ID]; ok && slices.Contains(detect.Classes, a.Class) {
			classes[t] = a.Class
			counts[a.Class]++
			log.DebugContext(ctx, "template classified", "template", trim(t, 200), "class", a.Class, "by", c.model)
		}
	}
	log.DebugContext(ctx, "classification batch", "templates", len(ts), "classified", len(classes), "classes", counts, "model", c.model)
	return classes, u, nil
}
