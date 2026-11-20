-- The learned models of metric series (metricml). Each series' state, saved when it changes, so a restart starts
-- from it and reads only the hours since; and every interval a series was anomalous in, kept, for training to leave
-- out and to show later.
CREATE TABLE metricml_series (
    key      text PRIMARY KEY,
    saved_at timestamptz NOT NULL,
    data     bytea NOT NULL
);
CREATE INDEX metricml_series_saved ON metricml_series (saved_at);

CREATE TABLE metricml_intervals (
    key      text NOT NULL,
    start_at timestamptz NOT NULL,
    end_at   timestamptz NOT NULL,
    PRIMARY KEY (key, start_at)
);
CREATE INDEX metricml_intervals_end ON metricml_intervals (end_at);
