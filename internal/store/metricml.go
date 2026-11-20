package store

import (
	"context"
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

// SaveMetricML saves the series' states that changed, the intervals that ended, and through, how far the models had
// read, as CursorMetricML, in one transaction.
func (s *Store) SaveMetricML(ctx context.Context, series []MetricMLSeries, intervals []MetricMLInterval, now, through time.Time) (err error) {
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
