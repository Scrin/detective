package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Scrin/detective/internal/alerts"
)

// SaveAlerts writes each alert as it stands, by its fingerprint and start, in one transaction.
func (s *Store) SaveAlerts(ctx context.Context, as []alerts.Alert) (err error) {
	ctx, end := s.call(ctx, OpAlerts, "alerts")
	defer end(&err)
	return s.inTx(ctx, func(tx pgx.Tx) error {
		for _, a := range as {
			ls, err := doc(a.Labels)
			if err != nil {
				return err
			}
			ann, err := doc(a.Annotations)
			if err != nil {
				return err
			}
			var ends any
			if !a.EndsAt.IsZero() {
				ends = a.EndsAt
			}
			if _, err := exec(ctx, tx, `INSERT INTO alerts (fingerprint, starts_at, ends_at, name, labels, annotations, generator_url,
				received_at, last_seen, group_key, receiver, join_only) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
				ON CONFLICT (fingerprint, starts_at) DO UPDATE SET ends_at = excluded.ends_at, annotations = excluded.annotations,
				generator_url = excluded.generator_url, last_seen = excluded.last_seen, group_key = excluded.group_key,
				receiver = excluded.receiver`,
				a.Fingerprint, a.StartsAt, ends, a.Name(), ls, ann, a.GeneratorURL, a.Received, a.LastSeen, a.GroupKey, a.Receiver,
				a.JoinOnly); err != nil {
				return err
			}
		}
		return nil
	})
}

// Alerts returns the alerts firing, and those received since since that have ended.
func (s *Store) Alerts(ctx context.Context, since time.Time) (_ []alerts.Alert, err error) {
	ctx, end := s.call(ctx, OpRead, "alerts")
	defer end(&err)
	rows, err := query(ctx, s.pool, `SELECT fingerprint, starts_at, ends_at, labels, annotations, generator_url, received_at, last_seen,
		group_key, receiver, join_only FROM alerts WHERE ends_at IS NULL OR received_at >= $1 ORDER BY starts_at, fingerprint`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []alerts.Alert
	for rows.Next() {
		var a alerts.Alert
		var ends *time.Time
		var ls, ann []byte
		if err := rows.Scan(&a.Fingerprint, &a.StartsAt, &ends, &ls, &ann, &a.GeneratorURL, &a.Received, &a.LastSeen, &a.GroupKey,
			&a.Receiver, &a.JoinOnly); err != nil {
			return nil, err
		}
		if ends != nil {
			a.EndsAt = *ends
		}
		if err := json.Unmarshal(ls, &a.Labels); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ann, &a.Annotations); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteEndedAlerts deletes the alerts that ended before before, and says how many.
func (s *Store) DeleteEndedAlerts(ctx context.Context, before time.Time) (_ int64, err error) {
	ctx, end := s.call(ctx, OpAlerts, "alerts")
	defer end(&err)
	tag, err := exec(ctx, s.pool, `DELETE FROM alerts WHERE ends_at < $1`, before)
	return tag.RowsAffected(), err
}
