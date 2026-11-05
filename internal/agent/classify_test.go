package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/redact"
)

// fake answers each request with the next canned reply and records the requests.
type fake struct {
	replies []string
	reqs    []llm.Request
}

func (f *fake) Chat(_ context.Context, req llm.Request) (*llm.Response, error) {
	f.reqs = append(f.reqs, req)
	reply := f.replies[0]
	f.replies = f.replies[1:]
	return &llm.Response{
		Choices:  []llm.Choice{{Message: llm.Message{Role: "assistant", Content: reply}, FinishReason: "stop"}},
		Usage:    llm.Usage{PromptTokens: 100, CompletionTokens: 20},
		Attempts: 2,
	}, nil
}

func TestClassify(t *testing.T) {
	r, err := redact.New([]string{"ip"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := []detect.Unclassified{
		{Template: "dial tcp <IP>: connection refused", Group: "shop", Workload: "api", Examples: []string{"dial tcp 192.0.2.7:5432: connection refused"}},
		{Template: "cache warmed with <NUM> entries", Group: "shop", Workload: "api", Level: "warn"},
		{Template: "left out by the answer"},
	}
	for _, rf := range []string{config.ResponseFormatJSONSchema, config.ResponseFormatNone} {
		f := &fake{replies: []string{"```json\n" + `{"templates": [{"id": "t1", "class": "error"}, {"id": "t2", "class": "info"}, {"id": "t9", "class": "error"}]}` + "\n```"}}
		cfg := &config.LLM{
			Model: "big", ClassifyModel: "small", Features: config.LLMFeatures{ResponseFormat: rf},
			ClassifyExtraBody: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
		}
		classes, usage, err := agent.NewClassifier(f, cfg, r).Classify(context.Background(), ts)
		if err != nil {
			t.Fatal(err)
		}
		if len(classes) != 2 || classes["dial tcp <IP>: connection refused"] != "error" || classes["cache warmed with <NUM> entries"] != "info" {
			t.Errorf("%s: classes = %v", rf, classes)
		}
		if usage.Requests != 1 || usage.Retries != 1 || usage.PromptTokens != 100 {
			t.Errorf("%s: usage = %+v", rf, usage)
		}
		req := f.reqs[0]
		if req.Model != "small" || req.Extra == nil {
			t.Errorf("%s: model %q, extra %v: want the classification model and its options", rf, req.Model, req.Extra)
		}
		text, _ := json.Marshal(req.Messages)
		if strings.Contains(string(text), "192.0.2.7") {
			t.Errorf("%s: an address reached the LLM: %s", rf, text)
		}
		switch rf {
		case config.ResponseFormatJSONSchema:
			if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil || !req.ResponseFormat.JSONSchema.Strict {
				t.Errorf("no strict schema: %+v", req.ResponseFormat)
			}
		default:
			if req.ResponseFormat != nil || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "JSON schema") {
				t.Errorf("without response_format the schema must be in the prompt: %+v", req.Messages)
			}
		}
	}
}
