package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/tracing"
)

//go:embed prompts/triage.md
var triagePrompt string

//go:embed prompts/investigate.md
var investigatePrompt string

// InvestigatePrompt names the investigation prompt's version.
const InvestigatePrompt = "investigate/4"

// TriagePrompt names the triage prompt's version. Every finding records it.
const TriagePrompt = "triage/15"

// maxCallsPerRound caps the tool calls run from one answer, and maxToolResult the characters of one result.
const (
	maxCallsPerRound = 4
	maxToolResult    = 4000
)

// Verdict is the model's judgement of a candidate.
type Verdict struct {
	Verdict    string   `json:"verdict"`
	Severity   string   `json:"severity"`
	Confidence string   `json:"confidence"`
	Title      string   `json:"title"`
	Summary    string   `json:"summary"`
	Causes     []Cause  `json:"causes"`
	NextChecks []string `json:"next_checks"`
	// Alerts say what's behind each alert from the people's own rules among the candidate's signals, one each: what
	// goes back to them beside it.
	Alerts []AlertNote `json:"alerts,omitempty"`
}

// AlertNote is what's behind one alert of the candidate's, by its alertname.
type AlertNote struct {
	Alert string `json:"alert"`
	Text  string `json:"text"`
}

// Cause is a probable cause and the evidence for it.
type Cause struct {
	Text     string   `json:"text"`
	Evidence []string `json:"evidence"`
	Quotes   []string `json:"quotes"`
}

// Verdicts, severities and confidences the model chooses from.
var (
	Verdicts     = []string{"anomaly", "expected", "inconclusive"}
	Severities   = []string{string(config.SeverityCritical), string(config.SeverityWarning), string(config.SeverityInfo)}
	Confidences  = []string{"high", "medium", "low"}
	stringArray  = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	verdictProps = map[string]any{
		"verdict":    map[string]any{"type": "string", "enum": Verdicts},
		"severity":   map[string]any{"type": "string", "enum": Severities},
		"confidence": map[string]any{"type": "string", "enum": Confidences},
		"title":      map[string]any{"type": "string"},
		"summary":    map[string]any{"type": "string"},
		"causes": map[string]any{"type": "array", "items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text":     map[string]any{"type": "string"},
				"evidence": stringArray,
				"quotes":   stringArray,
			},
			"required":             []string{"text", "evidence", "quotes"},
			"additionalProperties": false,
		}},
		"next_checks": stringArray,
	}
	verdictRequired = []string{"verdict", "severity", "confidence", "title", "summary", "causes", "next_checks"}
	verdictSchema   = map[string]any{
		"type":                 "object",
		"properties":           verdictProps,
		"required":             verdictRequired,
		"additionalProperties": false,
	}
	// verdictAlertsSchema is the verdict's for a candidate holding alerts from the people's own rules: with a note for
	// each. Only those candidates have it, so the others' judgements are asked for as before.
	verdictAlertsSchema = map[string]any{
		"type": "object",
		"properties": func() map[string]any {
			p := maps.Clone(verdictProps)
			p["alerts"] = map[string]any{"type": "array", "items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"alert": map[string]any{"type": "string"},
					"text":  map[string]any{"type": "string"},
				},
				"required":             []string{"alert", "text"},
				"additionalProperties": false,
			}}
			return p
		}(),
		"required":             append(slices.Clone(verdictRequired), "alerts"),
		"additionalProperties": false,
	}
)

// schemaFor is the verdict's schema for a judgement of c.
func schemaFor(c correlate.Candidate) map[string]any {
	if slices.ContainsFunc(c.Signals, func(s detect.Signal) bool { return s.Detector == alerts.DetectorName }) {
		return verdictAlertsSchema
	}
	return verdictSchema
}

// Case is one triage, recorded so it can be read and replayed: what the model saw, what it said and did, and what
// the verifier kept.
type Case struct {
	Candidate  string        `json:"candidate"`
	Model      string        `json:"model"`
	Prompt     string        `json:"prompt"`
	Pack       *Pack         `json:"pack"`
	Transcript []llm.Message `json:"transcript"`
	Answer     *Verdict      `json:"answer,omitempty"`
	Verdict    *Verdict      `json:"verdict,omitempty"`
	Problems   []string      `json:"problems,omitempty"`
	ToolCalls  int           `json:"tool_calls"`
	Usage      Usage         `json:"usage"`
	Error      string        `json:"error,omitempty"`
}

// Triager asks the model to judge candidates.
type Triager struct {
	llm      Chatter
	model    string
	features config.LLMFeatures
	extra    map[string]any
	rounds   int
	card     string
	tools    *Tools
	redact   *redact.Redactor
	// prompt is the system prompt, and promptName the version findings record: the built-in ones unless replaced.
	prompt, promptName string
	// Log, when set, gets each triage's start, tool calls and verifier problems at DEBUG.
	Log *slog.Logger
	// Observer, when set, is told what each triage decided, for metrics.
	Observer Observer
}

// Observer is told what triages decide, for metrics. Triages may run at once, so its methods must be safe for that.
type Observer interface {
	// ToolCall is one tool call the model asked for: the tool, or "other" for one that doesn't exist, and one of the
	// ToolOutcome constants.
	ToolCall(tool, outcome string)
	// Ended is how a triage's conversation ended, one of the Ending constants.
	Ended(ending string)
	// Verified is what the verifier did to a triage's answer.
	Verified(v Verification)
}

// What came of a tool call.
const (
	ToolOK      = "ok"      // an answer
	ToolEmpty   = "empty"   // nothing found: no series, lines, traces or alerts
	ToolCut     = "cut"     // an answer cut at the size a result may have
	ToolError   = "error"   // the tool failed, or its arguments were wrong
	ToolRefused = "refused" // not run: past the calls one answer may make
)

// How a triage's conversation ended.
const (
	EndingAnswered    = "answered"     // the model gave its verdict
	EndingAsked       = "asked"        // it stopped calling tools with an answer that wasn't the verdict, and was asked for it
	EndingForcedFinal = "forced_final" // it was still calling tools when the rounds ran out, and was asked for its verdict
	EndingRepaired    = "repaired"     // its verdict was unusable, and one repair fixed it
	EndingFailed      = "failed"       // no usable verdict: the LLM failed, or the repair didn't fix it
)

// NewTriager returns a triager with cfg's main model. card is the system card, if there is one.
func NewTriager(c Chatter, cfg *config.LLM, tools *Tools, r *redact.Redactor, card string) *Triager {
	return &Triager{
		llm: c, model: cfg.Model, features: cfg.Features, rounds: cfg.MaxToolRounds, card: card, tools: tools, redact: r,
		prompt: triagePrompt, promptName: TriagePrompt,
	}
}

// UsePrompt replaces the built-in triage prompt with text, which cases record as name: for trying a prompt out.
func (t *Triager) UsePrompt(text, name string) {
	t.prompt, t.promptName = text, name
}

// PromptName is the version of the triage prompt cases record.
func (t *Triager) PromptName() string { return t.promptName }

// Model returns the model that triages.
func (t *Triager) Model() string { return t.model }

// Triage asks the model about candidate c, with the evidence in p, and verifies the answer. The case is returned
// with whatever happened, including when err isn't nil.
func (t *Triager) Triage(ctx context.Context, c correlate.Candidate, p *Pack, maxLLM config.Severity) (*Case, error) {
	cs := &Case{Candidate: c.ID, Model: t.model, Prompt: t.promptName, Pack: p}
	system := t.prompt
	if t.card != "" {
		system += "\nAbout this environment:\n" + t.redact.String(t.card)
	}
	native := t.features.Tools == config.ToolsNative && t.tools != nil
	schema := schemaFor(c)
	system += t.toolsPrompt(native, t.rounds, schema)
	cs.Transcript = []llm.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: "The candidate: " + t.redact.String(c.Title) + "\n\nThe evidence:\n\n" + p.String()},
	}
	if log := t.log(); log.Enabled(ctx, slog.LevelDebug) {
		kinds := map[string]int{}
		for _, it := range p.Items {
			kinds[it.Kind]++
		}
		log.DebugContext(ctx, "triage started", "candidate", c.ID, "evidence", len(p.Items), "evidence_kinds", kinds,
			"evidence_bytes", len(p.String()), "native_tools", native)
	}
	v, ending, err := t.converse(ctx, cs, native, schema)
	if err != nil {
		cs.Error = err.Error()
		t.ended(ctx, cs, EndingFailed)
		return cs, err
	}
	repaired, err := t.verify(ctx, cs, v, p, c, maxLLM)
	switch {
	case err != nil:
		cs.Error = err.Error()
		t.ended(ctx, cs, EndingFailed)
		return cs, err
	case repaired:
		t.ended(ctx, cs, EndingRepaired)
	default:
		t.ended(ctx, cs, ending)
	}
	return cs, nil
}

// ended logs how a triage's conversation ended, and tells the observer.
func (t *Triager) ended(ctx context.Context, cs *Case, ending string) {
	t.log().DebugContext(ctx, "triage ended", "candidate", cs.Candidate, "ending", ending, "requests", cs.Usage.Requests,
		"tool_calls", cs.ToolCalls)
	if t.Observer != nil {
		t.Observer.Ended(ending)
	}
}

// verify checks the answer, asks once for a repair when it's unusable, and keeps what the evidence bears out.
func (t *Triager) verify(ctx context.Context, cs *Case, v *Verdict, p *Pack, c correlate.Candidate, maxLLM config.Severity) (repaired bool, err error) {
	ctx, span := tracing.Start(ctx, "verify")
	defer func() {
		span.SetAttributes(tracing.Problems.StringSlice(cs.Problems))
		tracing.End(span, &err)
	}()
	if problems := check(v); len(problems) > 0 {
		cs.Problems = append(cs.Problems, problems...)
		span.AddEvent("repair asked", trace.WithAttributes(tracing.Problems.StringSlice(problems)))
		v, err = t.repair(ctx, cs, problems, schemaFor(c))
		if err != nil {
			return false, err
		}
		repaired = true
	}
	cs.Answer = v
	kept, notes, did := verifyAll(*v, p, c, maxLLM)
	if t.Observer != nil {
		t.Observer.Verified(did)
	}
	cs.Verdict, cs.Problems = &kept, append(cs.Problems, notes...)
	if v.Severity != kept.Severity {
		span.SetAttributes(attribute.String("detective.severity.asked", v.Severity), tracing.Severity.String(kept.Severity))
	}
	span.SetAttributes(attribute.Int("detective.causes.kept", len(kept.Causes)), attribute.Int("detective.causes.asked", len(v.Causes)))
	for _, problem := range cs.Problems {
		t.log().DebugContext(ctx, "verifier", "candidate", c.ID, "problem", problem)
	}
	return repaired, nil
}

func (t *Triager) log() *slog.Logger { return logging.Or(t.Log) }

// purpose says what a case's requests are for, for the LLM client's log.
func purpose(cs *Case) string {
	if cs.Candidate == "" {
		return "investigate"
	}
	return "triage"
}

// Investigate answers a person's question about part of the infrastructure, starting from what's in p and using
// up to rounds of tool calls. The answer is checked like a triage's, except for severity, which it doesn't set.
func (t *Triager) Investigate(ctx context.Context, question string, p *Pack, rounds int) (*Case, error) {
	cs := &Case{Model: t.model, Prompt: InvestigatePrompt, Pack: p}
	system := investigatePrompt
	if t.card != "" {
		system += "\nAbout this environment:\n" + t.redact.String(t.card)
	}
	native := t.features.Tools == config.ToolsNative && t.tools != nil
	system += t.toolsPrompt(native, rounds, verdictSchema)
	cs.Transcript = []llm.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: "The question: " + t.redact.String(question) + "\n\nWhat Detective knows:\n\n" + p.String()},
	}
	saved := t.rounds
	t.rounds = rounds
	defer func() { t.rounds = saved }()
	v, _, err := t.converse(ctx, cs, native, verdictSchema)
	if err == nil {
		if problems := check(v); len(problems) > 0 {
			cs.Problems = append(cs.Problems, problems...)
			v, err = t.repair(ctx, cs, problems, verdictSchema)
		}
	}
	if err != nil {
		cs.Error = err.Error()
		return cs, err
	}
	cs.Answer = v
	kept, notes := Verify(*v, p, correlate.Candidate{}, config.SeverityInfo)
	kept.Severity = v.Severity // an answer to a question isn't notified, so its severity isn't capped
	for _, n := range notes {
		if strings.HasPrefix(n, "cause ") {
			cs.Problems = append(cs.Problems, n)
		}
	}
	cs.Verdict = &kept
	return cs, nil
}

// converse runs the tool rounds and returns the model's verdict, and how the conversation ended: with the verdict in
// the model's own answer, or asked for after an answer that wasn't one or after the rounds ran out.
func (t *Triager) converse(ctx context.Context, cs *Case, native bool, schema map[string]any) (*Verdict, string, error) {
	ending := EndingAnswered // without tool rounds, the one answer is the model's own
	ask := "Give your judgement now."
	for round := 0; round < t.rounds && t.tools != nil; round++ {
		ending = EndingForcedFinal
		req := llm.Request{Model: t.model, Messages: cs.Transcript, Extra: t.extra, Purpose: purpose(cs)}
		if native {
			req.Tools = t.tools.Definitions()
			req.ToolChoice = "auto"
		} else if t.features.ResponseFormat != config.ResponseFormatNone {
			req.ResponseFormat = &llm.ResponseFormat{Type: "json_object"}
		}
		resp, err := t.llm.Chat(ctx, req)
		if err != nil {
			return nil, "", err
		}
		cs.Usage.add(resp)
		msg := resp.Message()
		msg.ReasoningContent, msg.Reasoning = "", ""
		calls := msg.ToolCalls
		if !native {
			calls = promptCalls(msg.Content)
		}
		if len(calls) == 0 {
			var v Verdict
			cut := resp.Choices[0].FinishReason == "length"
			if !cut && decodeObject(msg.Content, &v) == nil && v.Verdict != "" {
				cs.Transcript = append(cs.Transcript, msg)
				return &v, EndingAnswered, nil
			}
			// It has judged, but not in the verdict's form: keep what it said, so the last word puts that judgement
			// in the form rather than judging afresh. An answer cut off is left out.
			ending = EndingAsked
			if !cut && strings.TrimSpace(msg.Content) != "" {
				cs.Transcript = append(cs.Transcript, msg)
				ask = "Give that judgement as the verdict object."
			}
			break
		}
		cs.Transcript = append(cs.Transcript, msg)
		for i, call := range calls {
			result := "not run: at most 4 tools per answer"
			if i < maxCallsPerRound {
				result = t.run(ctx, cs, call)
			} else {
				t.toolCall(call.Function.Name, ToolRefused)
			}
			if native {
				cs.Transcript = append(cs.Transcript, llm.Message{Role: "tool", ToolCallID: call.ID, Content: result})
			} else {
				cs.Transcript = append(cs.Transcript, llm.Message{Role: "user", Content: "The answer to " + call.Function.Name + ":\n" + result})
			}
		}
	}
	// The last word, in the verdict's schema and without tools.
	req := llm.Request{
		Model: t.model, Extra: t.extra, Purpose: purpose(cs),
		Messages: append(cs.Transcript, llm.Message{Role: "user", Content: ask}),
	}
	var v Verdict
	if err := answer(ctx, t.llm, t.features, req, "verdict", schema, &v, &cs.Usage); err != nil {
		return nil, "", err
	}
	raw, _ := json.Marshal(v)
	req.Messages = append(req.Messages, llm.Message{Role: "assistant", Content: string(raw)})
	cs.Transcript = req.Messages
	return &v, ending, nil
}

// toolCall tells the observer about a tool call, naming a tool that doesn't exist "other".
func (t *Triager) toolCall(name, outcome string) {
	if t.Observer == nil {
		return
	}
	if !slices.ContainsFunc(t.tools.Definitions(), func(d llm.Tool) bool { return d.Function.Name == name }) {
		name = "other"
	}
	t.Observer.ToolCall(name, outcome)
}

// toolOutcome says what came of a tool call from its answer and error, before the answer is cut.
func toolOutcome(out string, err error) string {
	switch {
	case err != nil:
		return ToolError
	case len(out) > maxToolResult:
		return ToolCut
	case strings.HasPrefix(out, "no "):
		return ToolEmpty // "no series", "no lines", "no traces", "no alerts", "no metric has series…"
	}
	return ToolOK
}

// run calls one tool and records its answer as evidence.
func (t *Triager) run(ctx context.Context, cs *Case, call llm.ToolCall) (answer string) {
	cs.ToolCalls++
	ctx, span := toolSpan(ctx, call.Function.Name, call.ID, call.Function.Arguments)
	started := time.Now()
	out, err := t.tools.Call(ctx, call.Function.Name, json.RawMessage(call.Function.Arguments))
	defer func() {
		if tracing.CaptureContent() {
			span.SetAttributes(tracing.GenAIToolRes.String(answer))
		}
		if err != nil {
			span.SetAttributes(tracing.ErrorType.String("tool_error"))
		}
		tracing.Fail(span, err)
		span.End()
	}()
	t.log().DebugContext(ctx, "tool call", "candidate", cs.Candidate, "tool", call.Function.Name, "arguments", trim(call.Function.Arguments, 300),
		"result_bytes", len(out), "duration", time.Since(started), "err", err)
	t.toolCall(call.Function.Name, toolOutcome(out, err))
	if err != nil {
		out = "error: " + err.Error()
	}
	if len(out) > maxToolResult {
		// Every result stays in the conversation and is sent again with each request.
		out = out[:maxToolResult] + "\n… cut here; narrow the query to see more"
	}
	id := cs.Pack.Add(t.redact, "tool", call.Function.Name+" "+call.Function.Arguments, out, untrustedRE.MatchString(out))
	item, _ := cs.Pack.Item(id)
	return id + ": " + item.Text
}

// repair asks once for an answer without the problems found.
func (t *Triager) repair(ctx context.Context, cs *Case, problems []string, schema map[string]any) (*Verdict, error) {
	// The transcript ends with the answer being repaired.
	req := llm.Request{
		Model: t.model, Extra: t.extra, Purpose: purpose(cs),
		Messages: append(cs.Transcript,
			llm.Message{Role: "user", Content: "Your answer has problems:\n- " + strings.Join(problems, "\n- ") + "\nGive the corrected answer."}),
	}
	var fixed Verdict
	if err := answer(ctx, t.llm, t.features, req, "verdict", schema, &fixed, &cs.Usage); err != nil {
		return nil, err
	}
	if problems := check(&fixed); len(problems) > 0 {
		return nil, fmt.Errorf("the answer still has problems after a repair: %s", strings.Join(problems, "; "))
	}
	out, _ := json.Marshal(fixed)
	req.Messages = append(req.Messages, llm.Message{Role: "assistant", Content: string(out)})
	cs.Transcript = req.Messages
	return &fixed, nil
}

// toolsPrompt is what the system prompt gains when the model has tool rounds: without native tool calling, how to
// call the tools; and the verdict's form, so the answer that ends the rounds can be the verdict itself.
func (t *Triager) toolsPrompt(native bool, rounds int, schema map[string]any) string {
	if t.tools == nil || rounds <= 0 {
		return ""
	}
	s := "\n" + promptBudget(native, rounds) + promptVerdict(schema)
	if !native {
		s = "\n" + promptTools(t.tools.Definitions()) + s
	}
	return s
}

// promptBudget tells the model how many tools it may call: without it, a model that asks for one or two a turn spends
// its rounds before it has judged, and is asked for the verdict with a look it still wanted.
func promptBudget(native bool, rounds int) string {
	if !native {
		if rounds == 1 {
			return "You can call one tool, in one answer, before you judge.\n"
		}
		return fmt.Sprintf("You can call tools in up to %d answers, one in each, before you judge.\n", rounds)
	}
	where := fmt.Sprintf("in up to %d rounds", rounds)
	if rounds == 1 {
		where = "in one round"
	}
	return fmt.Sprintf("You can call tools %s, up to %d in each, before you judge: when checks don't depend on each "+
		"other's answers, make them in the same round.\n", where, maxCallsPerRound)
}

// promptVerdict tells the model the verdict's form from the start. Without it, a model with native tools ends its
// rounds in prose, which has to be asked for again in the form: a request more for every triage.
func promptVerdict(schema map[string]any) string {
	b, _ := json.Marshal(schema)
	return "When you have judged, stop calling tools and answer with only your verdict: one JSON object and nothing " +
		"else, matching this JSON schema:\n" + string(b) + "\n"
}

// promptTools describes the tools for an endpoint without native tool calling.
func promptTools(defs []llm.Tool) string {
	var b strings.Builder
	b.WriteString("You can call tools. To call one, answer only with {\"call\": {\"name\": \"<tool>\", \"arguments\": {…}}}; " +
		"to give your judgement, answer only with the verdict object. The tools:\n")
	for _, d := range defs {
		params, _ := json.Marshal(d.Function.Parameters)
		fmt.Fprintf(&b, "- %s: %s Parameters: %s\n", d.Function.Name, d.Function.Description, params)
	}
	return b.String()
}

// promptCalls reads a tool call from an answer in the prompt protocol.
func promptCalls(content string) []llm.ToolCall {
	var c struct {
		Call *struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"call"`
	}
	if decodeObject(content, &c) != nil || c.Call == nil || c.Call.Name == "" {
		return nil
	}
	return []llm.ToolCall{{ID: "call", Type: "function", Function: llm.FunctionCall{Name: c.Call.Name, Arguments: string(c.Call.Arguments)}}}
}
