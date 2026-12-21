package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// MetricMLSeries is one modelled series' saved state: its key and the models' encoding of it.
type MetricMLSeries struct {
	Key     string
	SavedAt time.Time
	Data    []byte
}

// MetricMLInterval is a span a modelled series was anomalous in.
type MetricMLInterval struct {
	Key      string
	From, To time.Time
}

// CursorMetricML is the cursor holding how far the models had read at their last checkpoint: every interval that
// ended by then is saved.
const CursorMetricML = "metricml"

// MetricMLPosition is where one modelled series stood at a stop: its key and the models' encoding of it.
type MetricMLPosition struct {
	Key  string
	Data []byte
}

// CursorMetricMLPositions is the cursor holding when the positions saved at the last stop were taken; there are none
// without it.
const CursorMetricMLPositions = "metricml_positions"

// The learned models' snapshots, saved together with each checkpoint, under MetricMLSnapshots: where their daily cap
// stands, and the HA replica each cluster's pushes are taken from, for a restart to carry on from.
const (
	MetricMLSnapshots     = "metricml/"
	MetricMLTiersSnapshot = "metricml/tiers"
	MetricMLPushSnapshot  = "metricml/push"
)

// SaveMetricMLPositions replaces the saved positions with ps, taken at at, in one transaction.
func (s *Store) SaveMetricMLPositions(ctx context.Context, ps []MetricMLPosition, at time.Time) (err error) {
	ctx, end := s.call(ctx, OpMetricML, "metricml_positions")
	defer end(&err)
	keys := make([]string, len(ps))
	data := make([][]byte, len(ps))
	for i, p := range ps {
		keys[i], data[i] = p.Key, p.Data
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := exec(ctx, tx, `DELETE FROM metricml_positions`); err != nil {
			return err
		}
		if len(ps) > 0 {
			if _, err := exec(ctx, tx, `INSERT INTO metricml_positions (key, data) SELECT * FROM unnest($1::text[], $2::bytea[])`,
				keys, data); err != nil {
				return err
			}
		}
		_, err := exec(ctx, tx, `INSERT INTO cursors (name, t) VALUES ($1, $2) ON CONFLICT (name) DO UPDATE SET t = excluded.t`,
			CursorMetricMLPositions, at)
		return err
	})
}

// TakeMetricMLPositions returns the positions saved at the last stop and when they were taken, and deletes them with
// their cursor in the same transaction, so they're put back once: a start after a crash finds none rather than an
// earlier stop's. ok is false when there are none.
func (s *Store) TakeMetricMLPositions(ctx context.Context) (_ []MetricMLPosition, at time.Time, ok bool, err error) {
	ctx, end := s.call(ctx, OpMetricML, "metricml_positions")
	defer end(&err)
	var ps []MetricMLPosition
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		ps, ok = nil, false
		switch err := queryRow(ctx, tx, `DELETE FROM cursors WHERE name = $1 RETURNING t`, CursorMetricMLPositions).Scan(&at); {
		case errors.Is(err, pgx.ErrNoRows):
			_, err := exec(ctx, tx, `DELETE FROM metricml_positions`)
			return err
		case err != nil:
			return err
		}
		rows, err := query(ctx, tx, `DELETE FROM metricml_positions RETURNING key, data`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p MetricMLPosition
			if err := rows.Scan(&p.Key, &p.Data); err != nil {
				return err
			}
			ps = append(ps, p)
		}
		ok = true
		return rows.Err()
	})
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return ps, at, ok, nil
}

// SaveMetricML saves the series' states that changed, the intervals that ended, and through, how far the models had
// read, as CursorMetricML, in one transaction; and deletes the states of the series forget names, the models having
// let them go, before it saves: one let go and back since is saved anew.
func (s *Store) SaveMetricML(ctx context.Context, series []MetricMLSeries, intervals []MetricMLInterval, forget []string, now, through time.Time) (err error) {
	ctx, end := s.call(ctx, OpMetricML, "metricml_series")
	defer end(&err)
	keys := make([]string, len(series))
	data := make([][]byte, len(series))
	for i, ser := range series {
		keys[i], data[i] = ser.Key, ser.Data
	}
	ikeys := make([]string, len(intervals))
	from := make([]time.Time, len(intervals))
	to := make([]time.Time, len(intervals))
	for i, iv := range intervals {
		ikeys[i], from[i], to[i] = iv.Key, iv.From, iv.To
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if len(forget) > 0 {
			if _, err := exec(ctx, tx, `DELETE FROM metricml_series WHERE key = ANY($1)`, forget); err != nil {
				return err
			}
		}
		if len(series) > 0 {
			if _, err := exec(ctx, tx, `
				INSERT INTO metricml_series (key, saved_at, data)
				SELECT k, $3, d FROM unnest($1::text[], $2::bytea[]) AS s (k, d)
				ON CONFLICT (key) DO UPDATE SET saved_at = EXCLUDED.saved_at, data = EXCLUDED.data`, keys, data, now); err != nil {
				return err
			}
		}
		if len(intervals) > 0 {
			if _, err := exec(ctx, tx, `
				INSERT INTO metricml_intervals (key, start_at, end_at)
				SELECT * FROM unnest($1::text[], $2::timestamptz[], $3::timestamptz[])
				ON CONFLICT (key, start_at) DO UPDATE SET end_at = EXCLUDED.end_at`, ikeys, from, to); err != nil {
				return err
			}
		}
		_, err := exec(ctx, tx, `INSERT INTO cursors (name, t) VALUES ($1, $2) ON CONFLICT (name) DO UPDATE SET t = excluded.t`,
			CursorMetricML, through)
		return err
	})
}

// MetricML returns the series' states saved since, and the intervals that ended since endedSince. States saved
// before since are deleted: their models are too old to start from.
func (s *Store) MetricML(ctx context.Context, since, endedSince time.Time) (_ []MetricMLSeries, _ []MetricMLInterval, err error) {
	ctx, end := s.call(ctx, OpMetricML, "metricml_series")
	defer end(&err)
	if _, err := exec(ctx, s.pool, `DELETE FROM metricml_series WHERE saved_at < $1`, since); err != nil {
		return nil, nil, err
	}
	rows, err := query(ctx, s.pool, `SELECT key, saved_at, data FROM metricml_series ORDER BY key`)
	if err != nil {
		return nil, nil, err
	}
	var series []MetricMLSeries
	for rows.Next() {
		var ser MetricMLSeries
		if err := rows.Scan(&ser.Key, &ser.SavedAt, &ser.Data); err != nil {
			rows.Close()
			return nil, nil, err
		}
		series = append(series, ser)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = query(ctx, s.pool, `SELECT key, start_at, end_at FROM metricml_intervals WHERE end_at >= $1 ORDER BY key, start_at`, endedSince)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var intervals []MetricMLInterval
	for rows.Next() {
		var iv MetricMLInterval
		if err := rows.Scan(&iv.Key, &iv.From, &iv.To); err != nil {
			return nil, nil, err
		}
		intervals = append(intervals, iv)
	}
	return series, intervals, rows.Err()
}

// DeleteMetricMLIntervals deletes the intervals that ended before before, and returns how many it deleted.
func (s *Store) DeleteMetricMLIntervals(ctx context.Context, before time.Time) (_ int64, err error) {
	ctx, end := s.call(ctx, OpMetricML, "metricml_intervals")
	defer end(&err)
	tag, err := exec(ctx, s.pool, `DELETE FROM metricml_intervals WHERE end_at < $1`, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// MetricMLIntervalsOf returns the intervals the series with key was anomalous in that ended since, oldest first.
func (s *Store) MetricMLIntervalsOf(ctx context.Context, key string, since time.Time) (_ []MetricMLInterval, err error) {
	ctx, end := s.call(ctx, OpRead, "metricml_intervals")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT key, start_at, end_at FROM metricml_intervals WHERE key = $1 AND end_at >= $2 ORDER BY start_at`, key, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetricMLInterval
	for rows.Next() {
		var iv MetricMLInterval
		if err := rows.Scan(&iv.Key, &iv.From, &iv.To); err != nil {
			return nil, err
		}
		out = append(out, iv)
	}
	return out, rows.Err()
}
