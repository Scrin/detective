CREATE TABLE candidates (
    id            TEXT PRIMARY KEY,
    fingerprint   TEXT NOT NULL,
    start_ms      INTEGER NOT NULL,
    end_ms        INTEGER,
    critical      INTEGER NOT NULL DEFAULT 0,
    title         TEXT NOT NULL,
    data          TEXT NOT NULL,
    annotation_id INTEGER,
    updated_ms    INTEGER NOT NULL
);
CREATE INDEX candidates_start ON candidates (start_ms);
CREATE INDEX candidates_fingerprint ON candidates (fingerprint, start_ms);
CREATE INDEX candidates_open ON candidates (end_ms) WHERE end_ms IS NULL;

CREATE TABLE templates (
    id       INTEGER PRIMARY KEY,
    template TEXT NOT NULL,
    path     TEXT NOT NULL,
    count    INTEGER NOT NULL
);

CREATE TABLE known_templates (
    key TEXT PRIMARY KEY
);

CREATE TABLE cursors (
    name TEXT PRIMARY KEY,
    t_ms INTEGER NOT NULL
);
