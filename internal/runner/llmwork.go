package runner

import (
	"context"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/store"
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
}

type triaged struct {
	candidate correlate.Candidate
	cs        *agent.Case
	err       error
	// took is how long the evidence and the LLM took, for the log.
	took time.Duration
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
	pack := w.builder.Build(ctx, t.candidate, t.others, t.at)
	cs, err := w.triager.Triage(ctx, t.candidate, pack, w.maxLLM)
	select {
	case w.triaged <- triaged{candidate: t.candidate, cs: cs, err: err, took: time.Since(started)}:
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
	classes, usage, err := w.classifier.Classify(ctx, batch)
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
	if c.err != nil {
		r.logs.classify.Warn("template classification", "templates", len(c.asked), "err", c.err)
		return
	}
	r.intake.SetClasses(c.classes)
	now := r.clk.Now()
	rows := make([]store.Classification, 0, len(c.classes))
	for t, class := range c.classes {
		rows = append(rows, store.Classification{Template: t, Class: class, Model: r.work.classifier.Model(), Prompt: agent.ClassifyPrompt, At: now})
	}
	if err := r.st.SaveClassifications(ctx, rows); err != nil {
		r.logs.store.Warn("store", "err", err)
	}
}
