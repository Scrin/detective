// Package store keeps Detective's state in PostgreSQL: candidates, findings, the log template catalogue, cursors, and
// snapshots of the history it learned. Losing it loses history, not function: baselines come back from the metrics
// store and Loki.
package store

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/version"
)

//go:embed migrations/*.sql
var migrations embed.FS

// runtimeDefaults are set on every connection unless the store's URL sets them: a stuck database fails a store call
// instead of stalling an evaluation.
var runtimeDefaults = map[string]string{"statement_timeout": "30s", "lock_timeout": "10s"}

// migrateLockKey is the advisory lock migrations run under, so two commands starting at once don't race.
const migrateLockKey int64 = 0x0de7ec7140001

// Store is Detective's database.
type Store struct {
	pool *pgxpool.Pool
	// conn is how the runner's lock connects: the pool's settings, outside the pool, so a full pool can't take it.
	conn         *pgx.ConnConfig
	passwordFile string
	// version is the schema's version after Migrate; applied, the migrations it applied to reach it.
	version int
	applied []string
	lock    runLock
	// observer hears of every call, for metrics.
	observer atomic.Pointer[Observer]
}

// What a store call is about, for its span and its observer. The runner counts store failures by the same names.
const (
	OpCandidate       = "candidate"
	OpFinding         = "finding"
	OpCursor          = "cursor"
	OpTemplates       = "templates"
	OpBaselines       = "baselines"
	OpClassifications = "classifications"
	OpRead            = "read"
	OpMetricML        = "metricml"
	OpAlerts          = "alerts"
	OpTraces          = "traces"
	OpLock            = "lock"
)

// TracesSnapshot is the snapshot of the error patterns the trace detector knows, for a restart to carry on from.
const TracesSnapshot = "traces/known"

// Observer hears of each store call: what it was about (an Op), how long it took and how it ended. A record that
// isn't there isn't a failure.
type Observer func(ctx context.Context, op string, took time.Duration, err error)

// Observe sets who hears of every store call from now on.
func (s *Store) Observe(o Observer) { s.observer.Store(&o) }

// call starts a store call: a client span named after its op, with the database's attributes and never the
// statements' arguments, and the clock for the observer. end ends both with the call's error.
func (s *Store) call(ctx context.Context, op, table string) (context.Context, func(*error)) {
	started := time.Now()
	attrs := []attribute.KeyValue{
		tracing.DBSystem.String("postgresql"), tracing.DBNamespace.String(s.conn.Database),
		tracing.ServerAddress.String(s.conn.Host),
	}
	if table != "" {
		attrs = append(attrs, tracing.DBCollection.String(table))
	}
	ctx, span := tracing.Start(ctx, "store "+op, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	return ctx, func(errp *error) {
		err := *errp
		if errors.Is(err, ErrNotFound) {
			err = nil
		}
		tracing.End(span, &err)
		if o := s.observer.Load(); o != nil {
			(*o)(ctx, op, time.Since(started), err)
		}
	}
}

// Open connects to the database cfg names and brings its schema up to date. command names the Detective command in
// application_name, so the database's own views show who is connected.
func Open(ctx context.Context, cfg config.Store, command string) (*Store, error) {
	s, err := New(cfg, command)
	if err != nil {
		return nil, err
	}
	if err := s.Migrate(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// New prepares a store on the database cfg names without connecting: connections open when they're first needed,
// and Migrate is the first that needs one.
func New(cfg config.Store, command string) (*Store, error) {
	return newStore(cfg, command, nil)
}

// newStore is New with a tracer on every connection, for tests that count statements.
func newStore(cfg config.Store, command string, tracer pgx.QueryTracer) (*Store, error) {
	if cfg.URL == "" {
		return nil, errors.New("store.url: is required: Detective keeps its state in PostgreSQL")
	}
	pc, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("store.url: %w", err)
	}
	params := pc.ConnConfig.RuntimeParams
	params["application_name"] = version.Product() + " " + command
	for k, v := range runtimeDefaults {
		if _, ok := params[k]; !ok {
			params[k] = v
		}
	}
	if cfg.MaxConnections > 0 {
		pc.MaxConns = int32(min(cfg.MaxConnections, 100)) //nolint:gosec // capped above
	}
	pc.ConnConfig.Tracer = tracer
	s := &Store{conn: pc.ConnConfig.Copy(), passwordFile: cfg.PasswordFile}
	if cfg.PasswordFile != "" {
		pc.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) error { return s.setPassword(cc) }
	}
	if s.pool, err = pgxpool.NewWithConfig(context.Background(), pc); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return s, nil
}

// setPassword puts the password file's content on cc, read now so a rotated password takes effect without a restart.
func (s *Store) setPassword(cc *pgx.ConnConfig) error {
	if s.passwordFile == "" {
		return nil
	}
	b, err := os.ReadFile(s.passwordFile)
	if err != nil {
		return fmt.Errorf("store.password_file: %w", err)
	}
	cc.Password = strings.TrimSpace(string(b))
	return nil
}

// Close closes the database, releasing the runner's lock if it holds it.
func (s *Store) Close() error {
	s.lock.close()
	s.pool.Close()
	return nil
}

// Target says which database the store is, for people: its host, database and user. Never the password.
func (s *Store) Target() (host, database, user string) {
	return s.conn.Host, s.conn.Database, s.conn.User
}

// Schema returns the schema's version and the migrations Migrate applied, for the log.
func (s *Store) Schema() (version int, applied []string) { return s.version, s.applied }

// Migrate connects and brings the schema up to date, in one transaction under an advisory lock.
func (s *Store) Migrate(ctx context.Context) error {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrateLockKey); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	var current int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	var applied []string
	latest := current
	for _, name := range names {
		var version int
		file := strings.TrimPrefix(name, "migrations/")
		if _, err := fmt.Sscanf(file, "%d_", &version); err != nil {
			return fmt.Errorf("migration %s: name must start with a number", file)
		}
		if version <= current {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		// Without arguments, pgx sends the file as one simple query, so it may hold many statements.
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("migration %s: %w", file, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
			return err
		}
		latest = version
		applied = append(applied, file)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	s.version, s.applied = latest, applied
	return nil
}

// querier is the pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// exec, query and queryRow clean every text argument (clean) before it reaches the database, lookups included, so
// a value matches whether it was cleaned on the way in or not. Times go in whole milliseconds, stored and compared
// alike, as the store always kept them: a finding's start in memory is finer than that, and compared with its own
// stored start, it must be the same time, not a later one.
func exec(ctx context.Context, q querier, sql string, args ...any) (pgconn.CommandTag, error) {
	return q.Exec(ctx, sql, cleanArgs(args)...)
}

func query(ctx context.Context, q querier, sql string, args ...any) (pgx.Rows, error) {
	return q.Query(ctx, sql, cleanArgs(args)...)
}

func queryRow(ctx context.Context, q querier, sql string, args ...any) pgx.Row {
	return q.QueryRow(ctx, sql, cleanArgs(args)...)
}

func cleanArgs(args []any) []any {
	for i, a := range args {
		switch v := a.(type) {
		case string:
			args[i] = clean(v)
		case []string:
			out := make([]string, len(v))
			for j, s := range v {
				out[j] = clean(s)
			}
			args[i] = out
		case time.Time:
			args[i] = time.UnixMilli(v.UnixMilli())
		case []time.Time:
			out := make([]time.Time, len(v))
			for j, t := range v {
				out[j] = time.UnixMilli(t.UnixMilli())
			}
			args[i] = out
		}
	}
	return args
}

// clean makes s storable as text: PostgreSQL refuses NUL bytes and invalid UTF-8, which log lines can hold. Both
// become U+FFFD, the replacement character, as they do in the JSON documents (doc), so a title reads the same in its
// column and in its candidate's data.
func clean(s string) string {
	if utf8.ValidString(s) && !strings.Contains(s, "\x00") {
		return s
	}
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", "\uFFFD"), "\uFFFD")
}

// doc encodes v for a jsonb column. encoding/json writes a NUL as the escape \u0000, which jsonb refuses, so it
// becomes \ufffd, the replacement character, as encoding/json already makes of invalid UTF-8.
func doc(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return noNUL(b), nil
}

var escNUL = []byte(`\u0000`)

// noNUL rewrites each escape \u0000 in the JSON b to \ufffd. Reading the escapes in order tells an escaped backslash
// followed by the text u0000, which stays, from the escape.
func noNUL(b []byte) []byte {
	if !bytes.Contains(b, escNUL) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 == len(b) {
			out = append(out, b[i])
			continue
		}
		if bytes.HasPrefix(b[i:], escNUL) {
			out = append(out, `\ufffd`...)
			i += len(escNUL) - 1
			continue
		}
		out = append(out, b[i], b[i+1])
		i++
	}
	return out
}

// at is t for a timestamptz column, or NULL when it's zero.
func at(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// Candidate is a stored candidate and the Grafana annotation that shows it.
type Candidate struct {
	correlate.Candidate
	AnnotationID int64 `json:"annotation_id,omitempty"`
}

// SaveCandidate inserts or updates a candidate. An annotation ID of 0 keeps the stored one.
func (s *Store) SaveCandidate(ctx context.Context, c correlate.Candidate, annotationID int64, now time.Time) (err error) {
	ctx, end := s.call(ctx, OpCandidate, "candidates")
	defer end(&err)
	data, err := doc(c)
	if err != nil {
		return err
	}
	var ann any
	if annotationID != 0 {
		ann = annotationID
	}
	_, err = exec(ctx, s.pool, `
		INSERT INTO candidates (id, short_id, fingerprint, start_at, end_at, critical, title, data, annotation_id, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (id) DO UPDATE SET
			end_at = excluded.end_at, critical = excluded.critical, title = excluded.title, data = excluded.data,
			annotation_id = COALESCE(excluded.annotation_id, candidates.annotation_id), updated_at = excluded.updated_at`,
		c.ID, correlate.ShortID(c.ID), c.Fingerprint, c.Start, at(c.End), c.Critical, c.Title, data, ann, now)
	return err
}

// DeleteCandidate removes a candidate, such as one folded into another, whose signals that one now holds.
func (s *Store) DeleteCandidate(ctx context.Context, id string) (err error) {
	ctx, end := s.call(ctx, OpCandidate, "candidates")
	defer end(&err)
	_, err = exec(ctx, s.pool, `DELETE FROM candidates WHERE id = $1`, id)
	return err
}

// Candidates returns candidates that started from `from` up to `to`, newest first, at most limit.
func (s *Store) Candidates(ctx context.Context, from, to time.Time, limit int) (_ []Candidate, err error) {
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	return candidates(query(ctx, s.pool, `SELECT data, COALESCE(annotation_id, 0) FROM candidates
		WHERE start_at >= $1 AND start_at < $2 ORDER BY start_at DESC, id DESC LIMIT $3`, from, to, limit))
}

// CandidatesByID returns the candidates with these IDs, in no particular order; an ID with no candidate is left out.
func (s *Store) CandidatesByID(ctx context.Context, ids []string) (_ []Candidate, err error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	return candidates(query(ctx, s.pool, `SELECT data, COALESCE(annotation_id, 0) FROM candidates WHERE id = ANY($1)`, ids))
}

// UntriagedCandidates returns candidates that started from `since` and have no finding, oldest first: those a
// restart caught waiting for triage.
func (s *Store) UntriagedCandidates(ctx context.Context, since time.Time) (_ []Candidate, err error) {
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	return candidates(query(ctx, s.pool, `SELECT c.data, COALESCE(c.annotation_id, 0) FROM candidates c
		LEFT JOIN findings f ON f.id = c.id WHERE f.id IS NULL AND c.start_at >= $1 ORDER BY c.start_at, c.id`, since))
}

// Candidate returns the candidate with id, or the one whose short ID it is.
func (s *Store) Candidate(ctx context.Context, id string) (_ Candidate, err error) {
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	cs, err := candidates(query(ctx, s.pool, `SELECT data, COALESCE(annotation_id, 0) FROM candidates
		WHERE id = $1 OR short_id = $1 ORDER BY id = $1 DESC, start_at DESC LIMIT 1`, id))
	if err != nil {
		return Candidate{}, err
	}
	if len(cs) == 0 {
		return Candidate{}, ErrNotFound
	}
	return cs[0], nil
}

// OpenCandidates returns candidates without an end.
func (s *Store) OpenCandidates(ctx context.Context) (_ []Candidate, err error) {
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	return candidates(query(ctx, s.pool, `SELECT data, COALESCE(annotation_id, 0) FROM candidates
		WHERE end_at IS NULL ORDER BY start_at, id`))
}

func candidates(rows pgx.Rows, err error) ([]Candidate, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var data []byte
		var c Candidate
		if err := rows.Scan(&data, &c.AnnotationID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &c.Candidate); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Starts returns the start times of candidates since `since`, by fingerprint, for recurrence.
func (s *Store) Starts(ctx context.Context, since time.Time) (_ map[string][]time.Time, err error) {
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT fingerprint, start_at FROM candidates WHERE start_at >= $1 ORDER BY start_at`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]time.Time{}
	for rows.Next() {
		var fp string
		var start time.Time
		if err := rows.Scan(&fp, &start); err != nil {
			return nil, err
		}
		out[fp] = append(out[fp], start)
	}
	return out, rows.Err()
}

// SaveTemplates replaces the stored template catalogue and known set with the intake's, in one transaction of two
// statements however many there are: each table's rows go as arrays.
func (s *Store) SaveTemplates(ctx context.Context, templates []detect.TemplateState, known []string) (err error) {
	ctx, end := s.call(ctx, OpTemplates, "templates")
	defer end(&err)
	// One row per ID, the last given: an upsert can't change a row twice in one statement.
	byID := make(map[int]int, len(templates))
	for i, t := range templates {
		byID[t.ID] = i
	}
	ids := make([]int64, 0, len(byID))
	texts := make([]string, 0, len(byID))
	paths := make([]string, 0, len(byID))
	counts := make([]int64, 0, len(byID))
	for i, t := range templates {
		if byID[t.ID] != i {
			continue
		}
		path, err := json.Marshal(t.Path)
		if err != nil {
			return err
		}
		ids, texts, paths, counts = append(ids, int64(t.ID)), append(texts, t.Template), append(paths, string(noNUL(path))), append(counts, int64(t.Count))
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := exec(ctx, tx, `
			INSERT INTO templates (id, template, path, count)
			SELECT i, t, p::jsonb, c FROM unnest($1::bigint[], $2::text[], $3::text[], $4::bigint[]) AS u (i, t, p, c)
			ON CONFLICT (id) DO UPDATE SET template = excluded.template, count = excluded.count`,
			ids, texts, paths, counts); err != nil {
			return err
		}
		_, err := exec(ctx, tx, `INSERT INTO known_templates (key) SELECT unnest($1::text[]) ON CONFLICT DO NOTHING`, known)
		return err
	})
}

// inTx runs f in a transaction, committed when f succeeds.
func (s *Store) inTx(ctx context.Context, f func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SaveSnapshots replaces the snapshots whose names start with prefix with snaps, in one transaction.
func (s *Store) SaveSnapshots(ctx context.Context, prefix string, snaps []detect.Snapshot, now time.Time) (err error) {
	// The log intake's rates go with its templates; the runner counts their failures as the templates'.
	op := OpTemplates
	switch prefix {
	case detect.BaselinePrefix:
		op = OpBaselines
	case MetricMLSnapshots, MetricMLTiersSnapshot:
		op = OpMetricML
	case TracesSnapshot:
		op = OpTraces
	}
	ctx, end := s.call(ctx, op, "snapshots")
	defer end(&err)
	names := make([]string, 0, len(snaps))
	fingerprints := make([]string, 0, len(snaps))
	until := make([]time.Time, 0, len(snaps))
	data := make([][]byte, 0, len(snaps))
	for _, sn := range snaps {
		if !strings.HasPrefix(sn.Name, prefix) {
			return fmt.Errorf("snapshot %s isn't under %s", sn.Name, prefix)
		}
		names, fingerprints, until, data = append(names, sn.Name), append(fingerprints, sn.Fingerprint), append(until, sn.Until), append(data, sn.Data)
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := exec(ctx, tx, `DELETE FROM snapshots WHERE starts_with(name, $1)`, prefix); err != nil {
			return err
		}
		_, err := exec(ctx, tx, `
			INSERT INTO snapshots (name, fingerprint, until_at, saved_at, data)
			SELECT n, f, u, $5, d FROM unnest($1::text[], $2::text[], $3::timestamptz[], $4::bytea[]) AS s (n, f, u, d)`,
			names, fingerprints, until, data, now)
		return err
	})
}

// Snapshots returns the snapshots whose names start with prefix.
func (s *Store) Snapshots(ctx context.Context, prefix string) (_ []detect.Snapshot, err error) {
	ctx, end := s.call(ctx, OpRead, "snapshots")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT name, fingerprint, until_at, data FROM snapshots WHERE starts_with(name, $1) ORDER BY name`, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []detect.Snapshot
	for rows.Next() {
		var sn detect.Snapshot
		if err := rows.Scan(&sn.Name, &sn.Fingerprint, &sn.Until, &sn.Data); err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// Templates returns the stored template catalogue and known set.
func (s *Store) Templates(ctx context.Context) (_ []detect.TemplateState, _ []string, err error) {
	ctx, end := s.call(ctx, OpRead, "templates")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT id, template, path, count FROM templates ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ts []detect.TemplateState
	for rows.Next() {
		var t detect.TemplateState
		var id, count int64
		var path []byte
		if err := rows.Scan(&id, &t.Template, &path, &count); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(path, &t.Path); err != nil {
			return nil, nil, err
		}
		t.ID, t.Count = int(id), int(count)
		ts = append(ts, t)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	krows, err := query(ctx, s.pool, `SELECT key FROM known_templates`)
	if err != nil {
		return nil, nil, err
	}
	known, err := pgx.CollectRows(krows, pgx.RowTo[string])
	return ts, known, err
}

// SaveFinding inserts or updates a finding. The case is stored when it's given and kept otherwise.
func (s *Store) SaveFinding(ctx context.Context, f finding.Finding, cs *agent.Case, now time.Time) (err error) {
	ctx, end := s.call(ctx, OpFinding, "findings")
	defer end(&err)
	return saveFinding(ctx, s.pool, f, cs, now)
}

// Rejudged stores f, a later judgement of a stored finding, with its case. The judgement it replaces moves to the
// finding's earlier judgements, with its case and the feedback it got; the new one starts without feedback.
func (s *Store) Rejudged(ctx context.Context, f finding.Finding, cs *agent.Case, now time.Time) (err error) {
	ctx, end := s.call(ctx, OpFinding, "findings")
	defer end(&err)
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := exec(ctx, tx, `
			INSERT INTO judgements (finding, seq, data, case_json, feedback, feedback_note, feedback_at, replaced_at)
			SELECT id, $1, data, case_json, feedback, feedback_note, feedback_at, $2 FROM findings WHERE id = $3`,
			f.Judgements()-1, now, f.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if err := saveFinding(ctx, tx, f, cs, now); err != nil {
			return err
		}
		_, err = exec(ctx, tx, `UPDATE findings SET feedback = NULL, feedback_note = NULL, feedback_at = NULL WHERE id = $1`, f.ID)
		return err
	})
}

// Judgement is an earlier judgement of a finding: the finding as it made it, with its case and feedback.
type Judgement struct {
	finding.Finding
	Case *agent.Case
}

// Judgements returns the earlier judgements of the finding with id, oldest first. The current one is the finding.
func (s *Store) Judgements(ctx context.Context, id string) (_ []Judgement, err error) {
	ctx, end := s.call(ctx, OpRead, "judgements")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT data, case_json, feedback, feedback_note, feedback_at FROM judgements
		WHERE finding = $1 ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Judgement
	for rows.Next() {
		f, caseJSON, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		j := Judgement{Finding: f}
		if caseJSON != nil {
			j.Case = &agent.Case{}
			if err := json.Unmarshal(caseJSON, j.Case); err != nil {
				return nil, err
			}
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func saveFinding(ctx context.Context, q querier, f finding.Finding, cs *agent.Case, now time.Time) error {
	data, err := doc(f)
	if err != nil {
		return err
	}
	var caseJSON []byte // NULL keeps the stored case
	if cs != nil {
		if caseJSON, err = doc(cs); err != nil {
			return err
		}
	}
	_, err = exec(ctx, q, `
		INSERT INTO findings (id, short_id, candidate, fingerprint, start_at, end_at, verdict, severity, confidence, title, data,
			case_json, notified, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (id) DO UPDATE SET
			end_at = excluded.end_at, verdict = excluded.verdict, severity = excluded.severity, confidence = excluded.confidence,
			title = excluded.title, data = excluded.data, notified = excluded.notified, updated_at = excluded.updated_at,
			case_json = COALESCE(excluded.case_json, findings.case_json)`,
		f.ID, f.Short(), f.ID, f.Fingerprint, f.Start, at(f.End), f.Verdict.Verdict, f.Verdict.Severity, f.Verdict.Confidence,
		f.Verdict.Title, data, caseJSON, f.Notified, now)
	return err
}

// Finding returns the finding with id, or the one whose short ID it is, with its case.
func (s *Store) Finding(ctx context.Context, id string) (_ finding.Finding, _ *agent.Case, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	row := queryRow(ctx, s.pool, `SELECT data, case_json, feedback, feedback_note, feedback_at FROM findings
		WHERE id = $1 OR short_id = $1 ORDER BY id = $1 DESC, start_at DESC LIMIT 1`, id)
	f, caseJSON, err := scanFinding(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return finding.Finding{}, nil, ErrNotFound
	}
	if err != nil {
		return finding.Finding{}, nil, err
	}
	var cs agent.Case
	if caseJSON != nil {
		if err := json.Unmarshal(caseJSON, &cs); err != nil {
			return finding.Finding{}, nil, err
		}
	}
	return f, &cs, nil
}

// ErrNotFound means no such record.
var ErrNotFound = errors.New("not found")

// Findings returns findings that started from `from` up to `to`, newest first, at most limit, without their cases.
func (s *Store) Findings(ctx context.Context, from, to time.Time, limit int) ([]finding.Finding, error) {
	return s.FindingsAfter(ctx, from, to, Position{}, limit)
}

// Position is a place in a list ordered newest first: the start and ID of the last row a page held. The next page
// begins after it. The zero Position is the list's beginning.
type Position struct {
	Start time.Time
	ID    string
}

// FindingsAfter is Findings from after a position, such as the last finding of the page before.
func (s *Store) FindingsAfter(ctx context.Context, from, to time.Time, after Position, limit int) (_ []finding.Finding, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	if after.ID == "" {
		return findings(query(ctx, s.pool, `SELECT data, NULL::jsonb, feedback, feedback_note, feedback_at FROM findings
			WHERE start_at >= $1 AND start_at < $2 ORDER BY start_at DESC, id DESC LIMIT $3`, from, to, limit))
	}
	return findings(query(ctx, s.pool, `SELECT data, NULL::jsonb, feedback, feedback_note, feedback_at FROM findings
		WHERE start_at >= $1 AND start_at < $2 AND (start_at, id) < ($3, $4) ORDER BY start_at DESC, id DESC LIMIT $5`,
		from, to, after.Start, after.ID, limit))
}

// FindingOf returns the finding of the candidate with id, without its case.
func (s *Store) FindingOf(ctx context.Context, id string) (_ finding.Finding, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	fs, err := findings(query(ctx, s.pool, `SELECT data, NULL::jsonb, feedback, feedback_note, feedback_at FROM findings WHERE id = $1`, id))
	if err != nil {
		return finding.Finding{}, err
	}
	if len(fs) == 0 {
		return finding.Finding{}, ErrNotFound
	}
	return fs[0], nil
}

// PastFindings returns the findings with any of fingerprints that started before `before`, newest first, at most
// limit.
func (s *Store) PastFindings(ctx context.Context, fingerprints []string, before time.Time, limit int) (_ []finding.Finding, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	if len(fingerprints) == 0 {
		return nil, nil
	}
	return findings(query(ctx, s.pool, `SELECT data, NULL::jsonb, feedback, feedback_note, feedback_at FROM findings
		WHERE fingerprint = ANY($1) AND start_at < $2 ORDER BY start_at DESC, id DESC LIMIT $3`, fingerprints, before, limit))
}

// FindingsWithFeedback returns the findings with any of fingerprints that started before `before` and that a person
// gave feedback on, newest first, at most limit. One judged again since comes as the judgement the feedback is on, the
// last of them when several have some.
func (s *Store) FindingsWithFeedback(ctx context.Context, fingerprints []string, before time.Time, limit int) (_ []finding.Finding, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	if len(fingerprints) == 0 {
		return nil, nil
	}
	return findings(query(ctx, s.pool, `SELECT data, NULL::jsonb, feedback, feedback_note, feedback_at FROM (
			SELECT DISTINCT ON (start_at, id) * FROM (
				SELECT id, start_at, NULL::integer AS seq, data, feedback, feedback_note, feedback_at FROM findings
				WHERE fingerprint = ANY($1) AND start_at < $2 AND feedback IS NOT NULL
				UNION ALL
				SELECT f.id, f.start_at, j.seq, j.data, j.feedback, j.feedback_note, j.feedback_at FROM findings f JOIN judgements j ON j.finding = f.id
				WHERE f.fingerprint = ANY($1) AND f.start_at < $2 AND j.feedback IS NOT NULL
			) judged ORDER BY start_at DESC, id DESC, seq DESC NULLS FIRST
		) latest ORDER BY start_at DESC, id DESC LIMIT $3`, fingerprints, before, limit))
}

// FindingsWithoutFeedback returns the findings with any of fingerprints that started before `before` and that nobody
// gave feedback on, in any of their judgements, newest first, at most limit.
func (s *Store) FindingsWithoutFeedback(ctx context.Context, fingerprints []string, before time.Time, limit int) (_ []finding.Finding, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	if len(fingerprints) == 0 {
		return nil, nil
	}
	return findings(query(ctx, s.pool, `SELECT data, NULL::jsonb, feedback, feedback_note, feedback_at FROM findings f
		WHERE fingerprint = ANY($1) AND start_at < $2 AND feedback IS NULL
			AND NOT EXISTS (SELECT 1 FROM judgements j WHERE j.finding = f.id AND j.feedback IS NOT NULL)
		ORDER BY start_at DESC, id DESC LIMIT $3`, fingerprints, before, limit))
}

func findings(rows pgx.Rows, err error) ([]finding.Finding, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []finding.Finding
	for rows.Next() {
		f, _, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// scanFinding reads a finding's data, its case (nil when there is none) and its feedback.
func scanFinding(row pgx.Row) (finding.Finding, []byte, error) {
	var data, caseJSON []byte
	var feedback, note *string
	var fbAt *time.Time
	if err := row.Scan(&data, &caseJSON, &feedback, &note, &fbAt); err != nil {
		return finding.Finding{}, nil, err
	}
	var f finding.Finding
	if err := json.Unmarshal(data, &f); err != nil {
		return finding.Finding{}, nil, err
	}
	setFeedback(&f, feedback, note, fbAt)
	return f, caseJSON, nil
}

func setFeedback(f *finding.Finding, feedback, note *string, at *time.Time) {
	if feedback != nil {
		f.Feedback = *feedback
	}
	if note != nil {
		f.FeedbackNote = *note
	}
	if at != nil {
		f.FeedbackAt = *at
	}
}

// OpenFeedback returns the feedback on the open findings that have some, by finding ID, for the live loop to follow
// as people give it: in the web UI, through the API or with detective feedback, which writes from another process.
func (s *Store) OpenFeedback(ctx context.Context) (_ map[string]string, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT id, feedback FROM findings WHERE end_at IS NULL AND feedback IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, feedback string
		if err := rows.Scan(&id, &feedback); err != nil {
			return nil, err
		}
		out[id] = feedback
	}
	return out, rows.Err()
}

// NotifiedSince returns when each finding whose alert went out at since or after last notified, for the daily cap to
// count an earlier run's notifications.
func (s *Store) NotifiedSince(ctx context.Context, since time.Time) (_ []time.Time, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	// A finding is saved when it notifies, so one that notified since was updated since.
	rows, err := query(ctx, s.pool, `SELECT data->>'alert_start' FROM findings WHERE notified AND updated_at >= $1 AND data ? 'alert_start'`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var at string
		if err := rows.Scan(&at); err != nil {
			return nil, err
		}
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, fmt.Errorf("finding's alert_start %q: %w", at, err)
		}
		if !t.Before(since) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

// SetFeedback records a person's feedback on a finding.
func (s *Store) SetFeedback(ctx context.Context, id, feedback, note string, at time.Time) (err error) {
	ctx, end := s.call(ctx, OpFinding, "findings")
	defer end(&err)
	tag, err := exec(ctx, s.pool, `UPDATE findings SET feedback = $1, feedback_note = $2, feedback_at = $3 WHERE id = $4`,
		feedback, note, at, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Classification is a log template's class and what produced it.
type Classification struct {
	Template string
	Class    string
	Model    string
	Prompt   string
	At       time.Time
}

// SaveClassifications stores template classes, replacing earlier ones for the same text, in one statement.
func (s *Store) SaveClassifications(ctx context.Context, cs []Classification) (err error) {
	ctx, end := s.call(ctx, OpClassifications, "classifications")
	defer end(&err)
	// One row per template, the last given: an upsert can't change a row twice in one statement.
	last := make(map[string]int, len(cs))
	for i, c := range cs {
		last[clean(c.Template)] = i
	}
	var templates, classes, models, prompts []string
	var ats []time.Time
	for i, c := range cs {
		if last[clean(c.Template)] != i {
			continue
		}
		templates, classes, models, prompts, ats = append(templates, c.Template), append(classes, c.Class), append(models, c.Model),
			append(prompts, c.Prompt), append(ats, c.At)
	}
	_, err = exec(ctx, s.pool, `
		INSERT INTO classifications (template, class, model, prompt, classified_at)
		SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::timestamptz[])
		ON CONFLICT (template) DO UPDATE SET class = excluded.class, model = excluded.model, prompt = excluded.prompt,
			classified_at = excluded.classified_at`,
		templates, classes, models, prompts, ats)
	return err
}

// Classes returns every stored template class, by template text.
func (s *Store) Classes(ctx context.Context) (_ map[string]string, err error) {
	ctx, end := s.call(ctx, OpRead, "classifications")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT template, class FROM classifications`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var t, c string
		if err := rows.Scan(&t, &c); err != nil {
			return nil, err
		}
		out[t] = c
	}
	return out, rows.Err()
}

// Cursor returns a named time, such as how far evaluation got. ok is false when it was never set.
func (s *Store) Cursor(ctx context.Context, name string) (t time.Time, ok bool, err error) {
	ctx, end := s.call(ctx, OpRead, "cursors")
	defer end(&err)
	err = queryRow(ctx, s.pool, `SELECT t FROM cursors WHERE name = $1`, name).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return t, true, nil
}

// SetCursor stores a named time.
func (s *Store) SetCursor(ctx context.Context, name string, t time.Time) (err error) {
	ctx, end := s.call(ctx, OpCursor, "cursors")
	defer end(&err)
	_, err = exec(ctx, s.pool, `INSERT INTO cursors (name, t) VALUES ($1, $2) ON CONFLICT (name) DO UPDATE SET t = excluded.t`, name, t)
	return err
}

// Stats is what the store holds, for metrics and the Status page: the server's version and the database's size;
// each table's bytes, with its indexes and TOAST, and rows; and the bytes of the snapshots a restart starts from,
// baselines and log_rates.
type Stats struct {
	Server    string
	Database  int64
	Bytes     map[string]int64
	Rows      map[string]int
	Snapshots map[string]int64
}

// Stats counts what the store holds.
func (s *Store) Stats(ctx context.Context) (_ Stats, err error) {
	ctx, end := s.call(ctx, OpRead, "")
	defer end(&err)
	out := Stats{Bytes: map[string]int64{}, Rows: map[string]int{}, Snapshots: map[string]int64{}}
	if err := s.pool.QueryRow(ctx, `SELECT split_part(current_setting('server_version'), ' ', 1), pg_database_size(current_database())`).
		Scan(&out.Server, &out.Database); err != nil {
		return out, err
	}
	rows, err := s.pool.Query(ctx, `SELECT c.relname, pg_total_relation_size(c.oid) FROM pg_class c
		WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND c.relname <> 'schema_migrations'`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var name string
		var n int64
		if err := rows.Scan(&name, &n); err != nil {
			rows.Close()
			return out, err
		}
		out.Bytes[name] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	for t := range out.Bytes {
		var n int
		// The table names come from the database's own catalogue, quoted as identifiers.
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{t}.Sanitize()).Scan(&n); err != nil {
			return out, err
		}
		out.Rows[t] = n
	}
	for kind, where := range map[string]string{"baselines": "starts_with(name, $1)", "log_rates": "name = $1"} {
		arg := detect.BaselinePrefix
		if kind == "log_rates" {
			arg = detect.IntakeSnapshot
		}
		var n int64
		if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(octet_length(data)), 0) FROM snapshots WHERE `+where, arg).Scan(&n); err != nil {
			return out, err
		}
		out.Snapshots[kind] = n
	}
	return out, nil
}

// CaseSummary is what a triage's case says about how it went, without its evidence or transcript: the LLM's usage,
// the tool calls, the verifier's notes, and how many causes it kept.
type CaseSummary struct {
	Usage     agent.Usage
	ToolCalls int
	Problems  []string
	Kept      int
}

// Judged is a finding as it stands (Seq 0), or one of its earlier judgements (Seq 1 for the first), with a summary
// of its case.
type Judged struct {
	finding.Finding
	Seq  int
	Case CaseSummary
}

// caseSummary are the columns of a case's summary, pulled out of its jsonb by the database, so the cases themselves
// stay there.
const caseSummary = `%[1]s->'usage', COALESCE((%[1]s->>'tool_calls')::int, 0), %[1]s->'problems',
	CASE WHEN jsonb_typeof(%[1]s->'verdict'->'causes') = 'array' THEN jsonb_array_length(%[1]s->'verdict'->'causes') ELSE 0 END`

// JudgedBetween returns the findings that started from `from` up to `to`, with their earlier judgements, each with
// a summary of its case: per finding, its earlier judgements oldest first, then the finding.
func (s *Store) JudgedBetween(ctx context.Context, from, to time.Time) (_ []Judged, err error) {
	ctx, end := s.call(ctx, OpRead, "findings")
	defer end(&err)
	rows, err := query(ctx, s.pool, `
		SELECT data, feedback, feedback_note, feedback_at, 0 AS seq, start_at, id, 1 AS current, `+fmt.Sprintf(caseSummary, "case_json")+`
			FROM findings WHERE start_at >= $1 AND start_at < $2
		UNION ALL
		SELECT j.data, j.feedback, j.feedback_note, j.feedback_at, j.seq, f.start_at, f.id, 0, `+fmt.Sprintf(caseSummary, "j.case_json")+`
			FROM judgements j JOIN findings f ON f.id = j.finding WHERE f.start_at >= $1 AND f.start_at < $2
		ORDER BY start_at, id, current, seq`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Judged
	for rows.Next() {
		var data, usage, problems []byte
		var feedback, note *string
		var fbAt *time.Time
		var start time.Time
		var id string
		var seq, current, toolCalls, kept int
		if err := rows.Scan(&data, &feedback, &note, &fbAt, &seq, &start, &id, &current, &usage, &toolCalls, &problems, &kept); err != nil {
			return nil, err
		}
		j := Judged{Seq: seq, Case: CaseSummary{ToolCalls: toolCalls, Kept: kept}}
		if err := json.Unmarshal(data, &j.Finding); err != nil {
			return nil, err
		}
		setFeedback(&j.Finding, feedback, note, fbAt)
		if usage != nil {
			if err := json.Unmarshal(usage, &j.Case.Usage); err != nil {
				return nil, err
			}
		}
		if problems != nil {
			if err := json.Unmarshal(problems, &j.Case.Problems); err != nil {
				return nil, err
			}
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Earliest returns when the first candidate started, or false when there is none.
func (s *Store) Earliest(ctx context.Context) (_ time.Time, _ bool, err error) {
	ctx, end := s.call(ctx, OpRead, "candidates")
	defer end(&err)
	var t *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT min(start_at) FROM candidates`).Scan(&t); err != nil || t == nil {
		return time.Time{}, false, err
	}
	return *t, true, nil
}

// Version changes whenever a candidate or finding is stored or changed, feedback included, so what's computed from
// them can be kept until then.
func (s *Store) Version(ctx context.Context) (_ string, err error) {
	ctx, end := s.call(ctx, OpRead, "")
	defer end(&err)
	var nc, nf int64
	var mc, mf, fb *time.Time
	err = s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM candidates), (SELECT max(updated_at) FROM candidates),
		(SELECT count(*) FROM findings), (SELECT max(updated_at) FROM findings), (SELECT max(feedback_at) FROM findings)`).
		Scan(&nc, &mc, &nf, &mf, &fb)
	micro := func(t *time.Time) int64 {
		if t == nil {
			return 0
		}
		return t.UnixMicro()
	}
	return fmt.Sprintf("%d/%d/%d/%d/%d", nc, micro(mc), nf, micro(mf), micro(fb)), err
}
