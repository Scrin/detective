-- The alerts Alertmanager sent to the webhook (internal/alerts): each firing of an alert, by its fingerprint and
-- start, as last received. Those still firing (no ends_at) are taken back at a start; those that ended are kept a
-- week, and those received in the last day count against alerts.max_per_day after a restart.
CREATE TABLE alerts (
    fingerprint   text        NOT NULL,
    starts_at     timestamptz NOT NULL,
    ends_at       timestamptz,
    name          text        NOT NULL,
    labels        jsonb       NOT NULL,
    annotations   jsonb       NOT NULL,
    generator_url text        NOT NULL,
    received_at   timestamptz NOT NULL,
    last_seen     timestamptz NOT NULL,
    group_key     text        NOT NULL,
    receiver      text        NOT NULL,
    join_only     boolean     NOT NULL,
    PRIMARY KEY (fingerprint, starts_at)
);
CREATE INDEX alerts_firing ON alerts (starts_at) WHERE ends_at IS NULL;
