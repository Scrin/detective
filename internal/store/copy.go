package store

// Copying a store from SQLite, where Detective kept it before PostgreSQL, for `detective store copy`. This file, its
// test and the SQLite driver go once no store is left to move.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite" // the CGO-free SQLite driver, read-only here

	"github.com/Scrin/detective/internal/correlate"
)

// SQLiteSchema is the schema the last Detective that kept its store in SQLite left it at: the only one the copy reads.
const SQLiteSchema = 5

// CopyReport is what a copy moved: each table's rows, the rows left out because their key, once cleaned, was
// another row's, and how far the copied Detective had evaluated.
type CopyReport struct {
	Rows      map[string]int64
	Skipped   map[string]int64
	Evaluated time.Time
}

// sqliteTable is how one table moves: the SQLite query that reads it, PostgreSQL's columns for it, and the
// conversion of each row. key is the index of the column that must stay unique once cleaned, or -1.
type sqliteTable struct {
	name    string
	query   string
	columns []string
	key     int
	convert func(scan func(...any) error) ([]any, error)
}

// fromMS is a time in milliseconds for a timestamptz, or NULL.
func fromMS(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return time.UnixMilli(v.Int64)
}

// fromText is optional text, cleaned, or NULL.
func fromText(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return clean(v.String)
}

// fromCase is a case's JSON for jsonb: SQLite stored no case as ”.
func fromCase(s string) any {
	if s == "" {
		return nil
	}
	return noNUL([]byte(s))
}

// sqliteTables lists the tables in the order they're copied: findings before the judgements that refer to them.
var sqliteTables = []sqliteTable{
	{
		name:    "candidates",
		query:   `SELECT id, fingerprint, start_ms, end_ms, critical, title, data, annotation_id, updated_ms FROM candidates`,
		columns: []string{"id", "short_id", "fingerprint", "start_at", "end_at", "critical", "title", "data", "annotation_id", "updated_at"},
		key:     0,
		convert: func(scan func(...any) error) ([]any, error) {
			var id, fp, title, data string
			var start, updated, critical int64
			var end, ann sql.NullInt64
			if err := scan(&id, &fp, &start, &end, &critical, &title, &data, &ann, &updated); err != nil {
				return nil, err
			}
			var annotation any
			if ann.Valid {
				annotation = ann.Int64
			}
			return []any{
				clean(id), correlate.ShortID(id), clean(fp), time.UnixMilli(start), fromMS(end), critical != 0, clean(title),
				noNUL([]byte(data)), annotation, time.UnixMilli(updated),
			}, nil
		},
	},
	{
		name: "findings",
		query: `SELECT id, candidate, fingerprint, start_ms, end_ms, verdict, severity, confidence, title, data, case_json, notified,
			feedback, feedback_note, feedback_ms, updated_ms FROM findings`,
		columns: []string{
			"id", "short_id", "candidate", "fingerprint", "start_at", "end_at", "verdict", "severity", "confidence", "title", "data",
			"case_json", "notified", "feedback", "feedback_note", "feedback_at", "updated_at",
		},
		key: 0,
		convert: func(scan func(...any) error) ([]any, error) {
			var id, cand, fp, verdict, severity, confidence, title, data, caseJSON string
			var start, updated, notified int64
			var end, fbAt sql.NullInt64
			var fb, note sql.NullString
			if err := scan(&id, &cand, &fp, &start, &end, &verdict, &severity, &confidence, &title, &data, &caseJSON, &notified,
				&fb, &note, &fbAt, &updated); err != nil {
				return nil, err
			}
			return []any{
				clean(id), correlate.ShortID(id), clean(cand), clean(fp), time.UnixMilli(start), fromMS(end), clean(verdict), clean(severity),
				clean(confidence), clean(title), noNUL([]byte(data)), fromCase(caseJSON), notified != 0, fromText(fb), fromText(note),
				fromMS(fbAt), time.UnixMilli(updated),
			}, nil
		},
	},
	{
		name:    "judgements",
		query:   `SELECT finding, seq, data, case_json, feedback, feedback_note, feedback_ms, replaced_ms FROM judgements`,
		columns: []string{"finding", "seq", "data", "case_json", "feedback", "feedback_note", "feedback_at", "replaced_at"},
		key:     -1,
		convert: func(scan func(...any) error) ([]any, error) {
			var fid, data, caseJSON string
			var seq, replaced int64
			var fb, note sql.NullString
			var fbAt sql.NullInt64
			if err := scan(&fid, &seq, &data, &caseJSON, &fb, &note, &fbAt, &replaced); err != nil {
				return nil, err
			}
			return []any{
				clean(fid), int32(seq), noNUL([]byte(data)), fromCase(caseJSON), fromText(fb), fromText(note), fromMS(fbAt), //nolint:gosec // judgements of one finding, a handful
				time.UnixMilli(replaced),
			}, nil
		},
	},
	{
		name:    "templates",
		query:   `SELECT id, template, path, count FROM templates`,
		columns: []string{"id", "template", "path", "count"},
		key:     -1,
		convert: func(scan func(...any) error) ([]any, error) {
			var id, count int64
			var template, path string
			if err := scan(&id, &template, &path, &count); err != nil {
				return nil, err
			}
			return []any{id, clean(template), noNUL([]byte(path)), count}, nil
		},
	},
	{
		name:    "known_templates",
		query:   `SELECT key FROM known_templates`,
		columns: []string{"key"},
		key:     0,
		convert: func(scan func(...any) error) ([]any, error) {
			var key string
			if err := scan(&key); err != nil {
				return nil, err
			}
			return []any{clean(key)}, nil
		},
	},
	{
		name:    "classifications",
		query:   `SELECT template, class, model, prompt, classified_ms FROM classifications`,
		columns: []string{"template", "class", "model", "prompt", "classified_at"},
		key:     0,
		convert: func(scan func(...any) error) ([]any, error) {
			var template, class, model, prompt string
			var at int64
			if err := scan(&template, &class, &model, &prompt, &at); err != nil {
				return nil, err
			}
			return []any{clean(template), clean(class), clean(model), clean(prompt), time.UnixMilli(at)}, nil
		},
	},
	{
		name:    "cursors",
		query:   `SELECT name, t_ms FROM cursors`,
		columns: []string{"name", "t"},
		key:     0,
		convert: func(scan func(...any) error) ([]any, error) {
			var name string
			var t int64
			if err := scan(&name, &t); err != nil {
				return nil, err
			}
			return []any{clean(name), time.UnixMilli(t)}, nil
		},
	},
	{
		name:    "snapshots",
		query:   `SELECT name, fingerprint, until_ms, saved_ms, data FROM snapshots`,
		columns: []string{"name", "fingerprint", "until_at", "saved_at", "data"},
		key:     0,
		convert: func(scan func(...any) error) ([]any, error) {
			var name, fp string
			var until, saved int64
			var data []byte
			if err := scan(&name, &fp, &until, &saved, &data); err != nil {
				return nil, err
			}
			return []any{clean(name), clean(fp), time.UnixMilli(until), time.UnixMilli(saved), data}, nil
		},
	},
}

// rowSource feeds one SQLite table's rows to COPY, converted, leaving out a row whose cleaned key an earlier one had.
type rowSource struct {
	rows    *sql.Rows
	table   sqliteTable
	seen    map[string]bool
	values  []any
	skipped int64
	err     error
}

func (r *rowSource) Next() bool {
	for r.err == nil && r.rows.Next() {
		r.values, r.err = r.table.convert(r.rows.Scan)
		if r.err != nil {
			return false
		}
		if r.table.key >= 0 {
			k, _ := r.values[r.table.key].(string)
			if r.seen[k] {
				r.skipped++
				continue
			}
			r.seen[k] = true
		}
		return true
	}
	return false
}

func (r *rowSource) Values() ([]any, error) { return r.values, r.err }

func (r *rowSource) Err() error { return errors.Join(r.err, r.rows.Err()) }

// CopyFromSQLite copies the SQLite store at path, as the last Detective that kept one left it, into this store, in
// one transaction: all of it or nothing. The store must be empty, unless replace, which empties it first. The copy
// holds the runner's lock, so no Detective runs on the store meanwhile. Text is cleaned and NUL escapes in JSON
// replaced, as the store does with everything it writes.
func (s *Store) CopyFromSQLite(ctx context.Context, path string, replace bool) (CopyReport, error) {
	rep := CopyReport{Rows: map[string]int64{}, Skipped: map[string]int64{}}
	if _, err := os.Stat(path); err != nil {
		return rep, fmt.Errorf("the SQLite store: %w", err)
	}
	// Read-only, so the copy can't change the source. A store a Detective closed cleanly has no write-ahead log left,
	// and opens as immutable, which needs no files beside it, so it reads from a read-only directory too. One with a
	// log must be read through it, which needs its shared-memory file: beside it, or made there.
	dsn := "file:" + path + "?immutable=1"
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() > 0 {
		dsn = "file:" + path + "?mode=ro&_pragma=busy_timeout(5000)"
	}
	src, err := sql.Open("sqlite", dsn)
	if err != nil {
		return rep, err
	}
	defer src.Close()
	var schema int
	if err := src.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&schema); err != nil {
		return rep, fmt.Errorf("the SQLite store %s: %w: is it a Detective store?", path, err)
	}
	if schema != SQLiteSchema {
		return rep, fmt.Errorf("the SQLite store %s is at schema %d, and the copy reads %d: start the last Detective that kept "+
			"its store in SQLite on it once, which brings it to %d, then copy it", path, schema, SQLiteSchema, SQLiteSchema)
	}
	if err := s.Migrate(ctx); err != nil {
		return rep, err
	}
	holder, err := s.Lock(ctx)
	if err != nil {
		return rep, err
	}
	if holder != "" {
		return rep, fmt.Errorf("%s runs on this store: stop it, then copy", holder)
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// A big store's COPY can outlast the 30 seconds every other statement gets.
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = 0`); err != nil {
			return err
		}
		if err := emptyFirst(ctx, tx, replace); err != nil {
			return err
		}
		for _, t := range sqliteTables {
			n, skipped, err := copyTable(ctx, tx, src, t)
			if err != nil {
				return fmt.Errorf("copying %s: %w", t.name, err)
			}
			rep.Rows[t.name], rep.Skipped[t.name] = n, skipped
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	var evaluated sql.NullInt64
	if err := src.QueryRowContext(ctx, `SELECT t_ms FROM cursors WHERE name = 'evaluated'`).Scan(&evaluated); err == nil && evaluated.Valid {
		rep.Evaluated = time.UnixMilli(evaluated.Int64)
	}
	return rep, nil
}

// emptyFirst checks the store is empty, or empties it when replace.
func emptyFirst(ctx context.Context, tx pgx.Tx, replace bool) error {
	names := make([]string, len(sqliteTables))
	for i, t := range sqliteTables {
		names[i] = t.name
	}
	if replace {
		_, err := tx.Exec(ctx, `TRUNCATE `+strings.Join(names, ", "))
		return err
	}
	var held []string
	for _, name := range names {
		var any bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM `+pgx.Identifier{name}.Sanitize()+`)`).Scan(&any); err != nil {
			return err
		}
		if any {
			held = append(held, name)
		}
	}
	if len(held) > 0 {
		return fmt.Errorf("the store already holds %s: copy into an empty one, or give -replace to empty it first",
			strings.Join(held, ", "))
	}
	return nil
}

// copyTable copies one table with COPY, and checks that every row read arrived or was left out for a repeated key.
func copyTable(ctx context.Context, tx pgx.Tx, src *sql.DB, t sqliteTable) (copied, skipped int64, err error) {
	var read int64
	if err := src.QueryRowContext(ctx, `SELECT count(*) FROM `+t.name).Scan(&read); err != nil { //nolint:gosec // table names are constants
		return 0, 0, err
	}
	rows, err := src.QueryContext(ctx, t.query)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	rs := &rowSource{rows: rows, table: t, seen: map[string]bool{}}
	copied, err = tx.CopyFrom(ctx, pgx.Identifier{t.name}, t.columns, rs)
	if err != nil {
		return 0, 0, err
	}
	if copied+rs.skipped != read {
		return 0, 0, fmt.Errorf("read %d rows but copied %d and left out %d", read, copied, rs.skipped)
	}
	return copied, rs.skipped, nil
}
