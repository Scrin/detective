package runner

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/tracing"
)

const (
	// classifyWait is how long a template first seen live waits for its class before keywords decide.
	classifyWait = 15 * time.Minute
	// classifyPerTick caps the templates handed to the classifier each evaluation. The provider's pacing sets the
	// real speed; this keeps one evaluation's work from queueing far ahead of it.
	classifyPerTick = 10 * agent.ClassifyBatch
)

// worker makes the LLM requests in the background, so evaluation never waits on the provider. Triage goes before
// classification. The loop hands it work and applies what comes back; only the loop touches the intake and the
// correlator.
type worker struct {
	classifier *agent.Classifier
	triager    *agent.Triager
	builder    *agent.Builder
	maxLLM     config.Severity
	// packed, when set, is told about each evidence pack built.
	packed func(*agent.Pack)

	jobs    chan []detect.Unclassified
	results chan classified
	triage  chan triageJob
	triaged chan triaged
	// inflight holds the templates handed over and not yet answered. Only the loop uses it.
	inflight map[string]bool
}

type classified struct {
	asked   []string
	classes map[string]string
	usage   agent.Usage
	err     error
}

type triageJob struct {
	candidate correlate.Candidate
	others    []correlate.Candidate
	at        time.Time
	// found links to the evaluation that opened the candidate, or where it grew.
	found trace.Link
	// again is set for judging a candidate again, the judgement-th time.
	again     *agent.Again
	judgement int
}

type triaged struct {
	candidate correlate.Candidate
	judgement int
	cs        *agent.Case
	err       error
	// took is how long the evidence and the LLM took, for the log.
	took time.Duration
	// span is the triage's span, whose trace the finding records.
	span trace.SpanContext
}

func newWorker() *worker {
	return &worker{
		jobs: make(chan []detect.Unclassified, 1), results: make(chan classified, 64),
		triage: make(chan triageJob, 64), triaged: make(chan triaged, 64),
		inflight: map[string]bool{},
	}
}

// run works until ctx ends, taking triage first.
func (w *worker) run(ctx context.Context) {
	var job []detect.Unclassified
	for {
		select {
		case t := <-w.triage:
			w.doTriage(ctx, t)
			continue
		case <-ctx.Done():
			return
		default:
		}
		if len(job) > 0 {
			job = w.classifyBatch(ctx, job)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case t := <-w.triage:
			w.doTriage(ctx, t)
		case job = <-w.jobs:
		}
	}
}

func (w *worker) doTriage(ctx context.Context, t triageJob) {
	started := time.Now()
	opts := []trace.SpanStartOption{trace.WithNewRoot()}
	if t.found.SpanContext.IsValid() {
		opts = append(opts, trace.WithLinks(t.found))
	}
	ctx, span := w.triager.StartTriage(ctx, t.candidate, opts...)
	var pack *agent.Pack
	if t.again != nil {
		span.SetAttributes(attribute.Int("detective.judgement", t.judgement), attribute.Int("detective.signals.added", len(t.again.Added)))
		pack = w.builder.BuildAgain(ctx, t.candidate, t.others, t.at, *t.again)
	} else {
		pack = w.builder.Build(ctx, t.candidate, t.others, t.at)
	}
	if w.packed != nil {
		w.packed(pack)
	}
	cs, err := w.triager.Triage(ctx, t.candidate, pack, w.maxLLM)
	agent.EndTriage(span, cs, err)
	if err != nil && ctx.Err() != nil {
		return // cut short by the stop, which says nothing about the LLM: the next start takes the candidate up again
	}
	select {
	case w.triaged <- triaged{candidate: t.candidate, judgement: t.judgement, cs: cs, err: err, took: time.Since(started), span: span.SpanContext()}:
	case <-ctx.Done():
	}
}

// classifyBatch classifies the first batch of job and returns the rest.
func (w *worker) classifyBatch(ctx context.Context, job []detect.Unclassified) []detect.Unclassified {
	batch := job[:min(len(job), agent.ClassifyBatch)]
	asked := make([]string, len(batch))
	for i, t := range batch {
		asked[i] = t.Template
	}
	ctx, span := tracing.Start(ctx, "classify templates", trace.WithNewRoot(), trace.WithAttributes(tracing.Templates.Int(len(batch)),
		tracing.GenAIModel.String(w.classifier.Model()), attribute.String("detective.prompt", agent.ClassifyPrompt)))
	classes, usage, err := w.classifier.Classify(ctx, batch)
	span.SetAttributes(attribute.Int("detective.classified", len(classes)))
	tracing.End(span, &err)
	select {
	case w.results <- classified{asked: asked, classes: classes, usage: usage, err: err}:
	case <-ctx.Done():
	}
	return job[len(batch):]
}

// classify applies the classes that came back since the last evaluation and, once the worker has finished, hands
// it the next templates waiting.
func (r *Runner) classify(ctx context.Context) {
	if r.work == nil || r.work.classifier == nil || r.intake == nil {
		return
	}
	for done := false; !done; {
		select {
		case c := <-r.work.results:
			r.applyClasses(ctx, c)
		default:
			done = true
		}
	}
	if len(r.work.inflight) > 0 {
		return
	}
	job := r.intake.Unclassified(classifyPerTick)
	if len(job) == 0 {
		return
	}
	for _, t := range job {
		r.work.inflight[t.Template] = true
	}
	r.work.jobs <- job
}

func (r *Runner) applyClasses(ctx context.Context, c classified) {
	for _, t := range c.asked {
		delete(r.work.inflight, t)
	}
	r.m.llmUsage("classify", c.usage, c.err)
	r.llmResult("template classification", c.err, r.clk.Now())
	if c.err != nil {
		r.logs.classify.Warn("template classification", "templates", len(c.asked), "err", c.err)
		return
	}
	r.m.classes(c.asked, c.classes)
	r.intake.SetClasses(c.classes)
	now := r.clk.Now()
	rows := make([]store.Classification, 0, len(c.classes))
	for t, class := range c.classes {
		rows = append(rows, store.Classification{Template: t, Class: class, Model: r.work.classifier.Model(), Prompt: agent.ClassifyPrompt, At: now})
	}
	if err := r.st.SaveClassifications(ctx, rows); err != nil {
		r.storeFailed(ctx, "classifications", err)
	}
}
