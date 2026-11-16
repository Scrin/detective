// Package store keeps Detective's state in SQLite: candidates, findings, the log template catalogue, cursors, and
// snapshots of the history it learned. Losing it loses history, not function: baselines come back from the metrics
// store and Loki.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the CGO-free SQLite driver

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store is the SQLite database.
type Store struct {
	db   *sql.DB
	path string
	// version is the schema's version after Open; applied, the migrations Open applied to reach it.
	version int
	applied []string
}

// Open opens or creates the database at path and brings its schema up to date. The database and its WAL are
// readable by Detective's user alone: they hold evidence, transcripts and people's notes.
func Open(ctx context.Context, path string) (*Store, error) {
	if err := private(path); err != nil {
		return nil, fmt.Errorf("store %s: %w", path, err)
	}
	// Temporary tables and indices stay in memory, so nothing is written outside the data directory, which may be
	// the only writable place, as with a read-only root filesystem.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)" +
		"&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer; one connection keeps writes from waiting on each other.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store %s: %w", path, err)
	}
	return s, nil
}

// private creates the database file readable by its owner alone, or makes an existing one so, with its WAL and
// shared memory, which SQLite creates with the database's mode.
func private(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Schema returns the schema's version and the migrations Open applied, for the log.
func (s *Store) Schema() (version int, applied []string) { return s.version, s.applied }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var current int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	s.version = current
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		var version int
		if _, err := fmt.Sscanf(strings.TrimPrefix(name, "migrations/"), "%d_", &version); err != nil {
			return fmt.Errorf("migration %s: name must start with a number", name)
		}
		if version <= current {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES (?)`, version); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.version = version
		s.applied = append(s.applied, strings.TrimPrefix(name, "migrations/"))
	}
	return nil
}

// Candidate is a stored candidate and the Grafana annotation that shows it.
type Candidate struct {
	correlate.Candidate
	AnnotationID int64 `json:"annotation_id,omitempty"`
}

func ms(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// SaveCandidate inserts or updates a candidate. An annotation ID of 0 keeps the stored one.
func (s *Store) SaveCandidate(ctx context.Context, c correlate.Candidate, annotationID int64, now time.Time) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	var ann any
	if annotationID != 0 {
		ann = annotationID
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO candidates (id, fingerprint, start_ms, end_ms, critical, title, data, annotation_id, updated_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			end_ms = excluded.end_ms, critical = excluded.critical, title = excluded.title, data = excluded.data,
			annotation_id = COALESCE(excluded.annotation_id, candidates.annotation_id), updated_ms = excluded.updated_ms`,
		c.ID, c.Fingerprint, c.Start.UnixMilli(), ms(c.End), c.Critical, c.Title, string(data), ann, now.UnixMilli())
	return err
}

// DeleteCandidate removes a candidate, such as one folded into another, whose signals that one now holds.
func (s *Store) DeleteCandidate(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM candidates WHERE id = ?`, id)
	return err
}

// Candidates returns candidates that started from `from` up to `to`, newest first, at most limit.
func (s *Store) Candidates(ctx context.Context, from, to time.Time, limit int) ([]Candidate, error) {
	return s.candidates(s.db.QueryContext(ctx, `SELECT data, COALESCE(annotation_id, 0) FROM candidates
		WHERE start_ms >= ? AND start_ms < ? ORDER BY start_ms DESC LIMIT ?`, from.UnixMilli(), to.UnixMilli(), limit))
}

// UntriagedCandidates returns candidates that started from `since` and have no finding, oldest first: those a
// restart caught waiting for triage.
func (s *Store) UntriagedCandidates(ctx context.Context, since time.Time) ([]Candidate, error) {
	return s.candidates(s.db.QueryContext(ctx, `SELECT c.data, COALESCE(c.annotation_id, 0) FROM candidates c
		LEFT JOIN findings f ON f.id = c.id WHERE f.id IS NULL AND c.start_ms >= ? ORDER BY c.start_ms`, since.UnixMilli()))
}

// Candidate returns the candidate with id, or the one whose short ID it is.
func (s *Store) Candidate(ctx context.Context, id string) (Candidate, error) {
	cs, err := s.candidates(s.db.QueryContext(ctx, `SELECT data, COALESCE(annotation_id, 0) FROM candidates WHERE id = ?`, id))
	if err != nil || len(cs) > 0 {
		return first(cs, err)
	}
	// A short ID is a hash, so it can't be looked up; candidates are few enough to scan their IDs.
	full, err := s.candidateID(ctx, id)
	if err != nil {
		return Candidate{}, err
	}
	return first(s.candidates(s.db.QueryContext(ctx, `SELECT data, COALESCE(annotation_id, 0) FROM candidates WHERE id = ?`, full)))
}

// candidateID is the ID of the candidate whose short ID is short. The rows are closed before it returns, as the
// store has one connection.
func (s *Store) candidateID(ctx context.Context, short string) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM candidates ORDER BY start_ms DESC`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		if correlate.ShortID(id) == short {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", ErrNotFound
}

func first(cs []Candidate, err error) (Candidate, error) {
	if err != nil {
		return Candidate{}, err
	}
	if len(cs) == 0 {
		return Candidate{}, ErrNotFound
	}
	return cs[0], nil
}

// OpenCandidates returns candidates without an end.
func (s *Store) OpenCandidates(ctx context.Context) ([]Candidate, error) {
	return s.candidates(s.db.QueryContext(ctx, `SELECT data, COALESCE(annotation_id, 0) FROM candidates
		WHERE end_ms IS NULL ORDER BY start_ms`))
}

func (s *Store) candidates(rows *sql.Rows, err error) ([]Candidate, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var data string
		var c Candidate
		if err := rows.Scan(&data, &c.AnnotationID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &c.Candidate); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Starts returns the start times of candidates since `since`, by fingerprint, for recurrence.
func (s *Store) Starts(ctx context.Context, since time.Time) (map[string][]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT fingerprint, start_ms FROM candidates WHERE start_ms >= ? ORDER BY start_ms`, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]time.Time{}
	for rows.Next() {
		var fp string
		var start int64
		if err := rows.Scan(&fp, &start); err != nil {
			return nil, err
		}
		out[fp] = append(out[fp], time.UnixMilli(start))
	}
	return out, rows.Err()
}

// SaveTemplates replaces the stored template catalogue and known set with the intake's.
func (s *Store) SaveTemplates(ctx context.Context, templates []detect.TemplateState, known []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range templates {
		path, err := json.Marshal(t.Path)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO templates (id, template, path, count) VALUES (?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET template = excluded.template, count = excluded.count`,
			t.ID, t.Template, string(path), t.Count); err != nil {
			return err
		}
	}
	for _, k := range known {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO known_templates (key) VALUES (?)`, k); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveSnapshots replaces the snapshots whose names start with prefix with snaps, in one transaction.
func (s *Store) SaveSnapshots(ctx context.Context, prefix string, snaps []detect.Snapshot, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE substr(name, 1, ?) = ?`, len(prefix), prefix); err != nil {
		return err
	}
	for _, sn := range snaps {
		if !strings.HasPrefix(sn.Name, prefix) {
			return fmt.Errorf("snapshot %s isn't under %s", sn.Name, prefix)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots (name, fingerprint, until_ms, saved_ms, data) VALUES (?, ?, ?, ?, ?)`,
			sn.Name, sn.Fingerprint, sn.Until.UnixMilli(), now.UnixMilli(), sn.Data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Snapshots returns the snapshots whose names start with prefix.
func (s *Store) Snapshots(ctx context.Context, prefix string) ([]detect.Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, fingerprint, until_ms, data FROM snapshots WHERE substr(name, 1, ?) = ? ORDER BY name`,
		len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []detect.Snapshot
	for rows.Next() {
		var sn detect.Snapshot
		var until int64
		if err := rows.Scan(&sn.Name, &sn.Fingerprint, &until, &sn.Data); err != nil {
			return nil, err
		}
		sn.Until = time.UnixMilli(until)
		out = append(out, sn)
	}
	return out, rows.Err()
}

// Templates returns the stored template catalogue and known set.
func (s *Store) Templates(ctx context.Context) ([]detect.TemplateState, []string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, template, path, count FROM templates ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ts []detect.TemplateState
	for rows.Next() {
		var t detect.TemplateState
		var path string
		if err := rows.Scan(&t.ID, &t.Template, &path, &t.Count); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal([]byte(path), &t.Path); err != nil {
			return nil, nil, err
		}
		ts = append(ts, t)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	krows, err := s.db.QueryContext(ctx, `SELECT key FROM known_templates`)
	if err != nil {
		return nil, nil, err
	}
	defer krows.Close()
	var known []string
	for krows.Next() {
		var k string
		if err := krows.Scan(&k); err != nil {
			return nil, nil, err
		}
		known = append(known, k)
	}
	return ts, known, krows.Err()
}

// SaveFinding inserts or updates a finding. The case is stored when it's given and kept otherwise.
func (s *Store) SaveFinding(ctx context.Context, f finding.Finding, cs *agent.Case, now time.Time) error {
	return saveFinding(ctx, s.db, f, cs, now)
}

// Rejudged stores f, a later judgement of a stored finding, with its case. The judgement it replaces moves to the
// finding's earlier judgements, with its case and the feedback it got; the new one starts without feedback.
func (s *Store) Rejudged(ctx context.Context, f finding.Finding, cs *agent.Case, now time.Time) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO judgements (finding, seq, data, case_json, feedback, feedback_note, feedback_ms, replaced_ms)
		SELECT id, ?, data, case_json, feedback, feedback_note, feedback_ms, ? FROM findings WHERE id = ?`,
		f.Judgements()-1, now.UnixMilli(), f.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := saveFinding(ctx, tx, f, cs, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE findings SET feedback = NULL, feedback_note = NULL, feedback_ms = NULL WHERE id = ?`, f.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// Judgement is an earlier judgement of a finding: the finding as it made it, with its case and feedback.
type Judgement struct {
	finding.Finding
	Case *agent.Case
}

// Judgements returns the earlier judgements of the finding with id, oldest first. The current one is the finding.
func (s *Store) Judgements(ctx context.Context, id string) ([]Judgement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data, case_json, feedback, feedback_note, feedback_ms FROM judgements
		WHERE finding = ? ORDER BY seq`, id)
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
		if caseJSON != "" {
			j.Case = &agent.Case{}
			if err := json.Unmarshal([]byte(caseJSON), j.Case); err != nil {
				return nil, err
			}
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func saveFinding(ctx context.Context, db execer, f finding.Finding, cs *agent.Case, now time.Time) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	caseJSON := ""
	if cs != nil {
		b, err := json.Marshal(cs)
		if err != nil {
			return err
		}
		caseJSON = string(b)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO findings (id, candidate, fingerprint, start_ms, end_ms, verdict, severity, confidence, title, data, case_json, notified, updated_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			end_ms = excluded.end_ms, verdict = excluded.verdict, severity = excluded.severity, confidence = excluded.confidence,
			title = excluded.title, data = excluded.data, notified = excluded.notified, updated_ms = excluded.updated_ms,
			case_json = CASE WHEN excluded.case_json = '' THEN findings.case_json ELSE excluded.case_json END`,
		f.ID, f.ID, f.Fingerprint, f.Start.UnixMilli(), ms(f.End), f.Verdict.Verdict, f.Verdict.Severity, f.Verdict.Confidence,
		f.Verdict.Title, string(data), caseJSON, f.Notified, now.UnixMilli())
	return err
}

// Finding returns the finding with id, or the one whose short ID it is, with its case.
func (s *Store) Finding(ctx context.Context, id string) (finding.Finding, *agent.Case, error) {
	// A short ID is a hash, so it can't be looked up; findings are few enough to scan.
	rows, err := s.db.QueryContext(ctx, `SELECT data, case_json, feedback, feedback_note, feedback_ms FROM findings ORDER BY start_ms DESC`)
	if err != nil {
		return finding.Finding{}, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		f, caseJSON, err := scanFinding(rows)
		if err != nil {
			return finding.Finding{}, nil, err
		}
		if f.ID != id && f.Short() != id {
			continue
		}
		var cs agent.Case
		if caseJSON != "" {
			if err := json.Unmarshal([]byte(caseJSON), &cs); err != nil {
				return finding.Finding{}, nil, err
			}
		}
		return f, &cs, nil
	}
	if err := rows.Err(); err != nil {
		return finding.Finding{}, nil, err
	}
	return finding.Finding{}, nil, ErrNotFound
}

// ErrNotFound means no such record.
var ErrNotFound = errors.New("not found")

// Findings returns findings that started from `from` up to `to`, newest first, at most limit, without their cases.
func (s *Store) Findings(ctx context.Context, from, to time.Time, limit int) ([]finding.Finding, error) {
	return s.findings(s.db.QueryContext(ctx, `SELECT data, '', feedback, feedback_note, feedback_ms FROM findings
		WHERE start_ms >= ? AND start_ms < ? ORDER BY start_ms DESC LIMIT ?`, from.UnixMilli(), to.UnixMilli(), limit))
}

// FindingOf returns the finding of the candidate with id, without its case.
func (s *Store) FindingOf(ctx context.Context, id string) (finding.Finding, error) {
	fs, err := s.findings(s.db.QueryContext(ctx, `SELECT data, '', feedback, feedback_note, feedback_ms FROM findings WHERE id = ?`, id))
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
func (s *Store) PastFindings(ctx context.Context, fingerprints []string, before time.Time, limit int) ([]finding.Finding, error) {
	if len(fingerprints) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(fingerprints)+2)
	for _, fp := range fingerprints {
		args = append(args, fp)
	}
	args = append(args, before.UnixMilli(), limit)
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(fingerprints)), ", ")
	return s.findings(s.db.QueryContext(ctx, `SELECT data, '', feedback, feedback_note, feedback_ms FROM findings
		WHERE fingerprint IN (`+marks+`) AND start_ms < ? ORDER BY start_ms DESC LIMIT ?`, args...))
}

func (s *Store) findings(rows *sql.Rows, err error) ([]finding.Finding, error) {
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

func scanFinding(rows *sql.Rows) (finding.Finding, string, error) {
	var data, caseJSON string
	var feedback, note sql.NullString
	var at sql.NullInt64
	if err := rows.Scan(&data, &caseJSON, &feedback, &note, &at); err != nil {
		return finding.Finding{}, "", err
	}
	var f finding.Finding
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return finding.Finding{}, "", err
	}
	f.Feedback, f.FeedbackNote = feedback.String, note.String
	if at.Valid {
		f.FeedbackAt = time.UnixMilli(at.Int64)
	}
	return f, caseJSON, nil
}

// SetFeedback records a person's feedback on a finding.
func (s *Store) SetFeedback(ctx context.Context, id, feedback, note string, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE findings SET feedback = ?, feedback_note = ?, feedback_ms = ? WHERE id = ?`,
		feedback, note, at.UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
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

// SaveClassifications stores template classes, replacing earlier ones for the same text.
func (s *Store) SaveClassifications(ctx context.Context, cs []Classification) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range cs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO classifications (template, class, model, prompt, classified_ms) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (template) DO UPDATE SET class = excluded.class, model = excluded.model, prompt = excluded.prompt,
				classified_ms = excluded.classified_ms`,
			c.Template, c.Class, c.Model, c.Prompt, c.At.UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Classes returns every stored template class, by template text.
func (s *Store) Classes(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT template, class FROM classifications`)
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
	var v int64
	err = s.db.QueryRowContext(ctx, `SELECT t_ms FROM cursors WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return time.UnixMilli(v), true, nil
}

// SetCursor stores a named time.
func (s *Store) SetCursor(ctx context.Context, name string, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO cursors (name, t_ms) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET t_ms = excluded.t_ms`, name, t.UnixMilli())
	return err
}

// Stats is what the store holds, for metrics: the bytes of its files, db and wal; the rows in each table; and the
// bytes of the snapshots a restart starts from, baselines and log_rates.
type Stats struct {
	Files     map[string]int64
	Rows      map[string]int
	Snapshots map[string]int64
}

// Stats counts what the store holds.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	out := Stats{Files: map[string]int64{}, Rows: map[string]int{}, Snapshots: map[string]int64{}}
	for file, path := range map[string]string{"db": s.path, "wal": s.path + "-wal"} {
		// A WAL that isn't there, as just after a checkpoint on close, is empty.
		if fi, err := os.Stat(path); err == nil {
			out.Files[file] = fi.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return out, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations'`)
	if err != nil {
		return out, err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return out, err
		}
		tables = append(tables, name)
	}
	// The store has one connection: the count queries below need it back.
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	for _, t := range tables {
		var n int
		// The table names come from SQLite's own catalogue, not from outside.
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM "`+t+`"`).Scan(&n); err != nil { //nolint:gosec // see above
			return out, err
		}
		out.Rows[t] = n
	}
	for kind, where := range map[string]string{"baselines": "name LIKE 'baseline/%'", "log_rates": "name = 'intake'"} {
		var n sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT sum(length(data)) FROM snapshots WHERE `+where).Scan(&n); err != nil { //nolint:gosec // constants
			return out, err
		}
		out.Snapshots[kind] = n.Int64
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

// JudgedBetween returns the findings that started from `from` up to `to`, with their earlier judgements, each with
// a summary of its case: per finding, its earlier judgements oldest first, then the finding.
func (s *Store) JudgedBetween(ctx context.Context, from, to time.Time) ([]Judged, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT data, case_json, feedback, feedback_note, feedback_ms, 0 AS seq, start_ms, id, 1 AS current FROM findings
			WHERE start_ms >= ? AND start_ms < ?
		UNION ALL
		SELECT j.data, j.case_json, j.feedback, j.feedback_note, j.feedback_ms, j.seq, f.start_ms, f.id, 0 FROM judgements j
			JOIN findings f ON f.id = j.finding WHERE f.start_ms >= ? AND f.start_ms < ?
		ORDER BY start_ms, id, current, seq`,
		from.UnixMilli(), to.UnixMilli(), from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Judged
	for rows.Next() {
		var data, caseJSON, id string
		var feedback, note sql.NullString
		var at sql.NullInt64
		var seq, start, current int64
		if err := rows.Scan(&data, &caseJSON, &feedback, &note, &at, &seq, &start, &id, &current); err != nil {
			return nil, err
		}
		j := Judged{Seq: int(seq)}
		if err := json.Unmarshal([]byte(data), &j.Finding); err != nil {
			return nil, err
		}
		j.Feedback, j.FeedbackNote = feedback.String, note.String
		if at.Valid {
			j.FeedbackAt = time.UnixMilli(at.Int64)
		}
		if caseJSON != "" {
			// Only what the summary needs: the decoder skips the evidence and transcript without keeping them.
			var cs struct {
				Usage     agent.Usage `json:"usage"`
				ToolCalls int         `json:"tool_calls"`
				Problems  []string    `json:"problems"`
				Verdict   *struct {
					Causes []struct{} `json:"causes"`
				} `json:"verdict"`
			}
			if err := json.Unmarshal([]byte(caseJSON), &cs); err != nil {
				return nil, err
			}
			j.Case = CaseSummary{Usage: cs.Usage, ToolCalls: cs.ToolCalls, Problems: cs.Problems}
			if cs.Verdict != nil {
				j.Case.Kept = len(cs.Verdict.Causes)
			}
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Earliest returns when the first candidate started, or false when there is none.
func (s *Store) Earliest(ctx context.Context) (time.Time, bool, error) {
	var ms sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT min(start_ms) FROM candidates`).Scan(&ms); err != nil {
		return time.Time{}, false, err
	}
	return time.UnixMilli(ms.Int64), ms.Valid, nil
}

// Version changes whenever a candidate or finding is stored or changed, feedback included, so what's computed from
// them can be kept until then.
func (s *Store) Version(ctx context.Context) (string, error) {
	var nc, mc, nf, mf, fb int64
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM candidates), (SELECT coalesce(max(updated_ms), 0) FROM candidates),
		(SELECT count(*) FROM findings), (SELECT coalesce(max(updated_ms), 0) FROM findings),
		(SELECT coalesce(max(feedback_ms), 0) FROM findings)`).Scan(&nc, &mc, &nf, &mf, &fb)
	return fmt.Sprintf("%d/%d/%d/%d/%d", nc, mc, nf, mf, fb), err
}
