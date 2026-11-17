-- Findings: the LLM's verdict on a candidate, the case behind it (evidence, transcript), and the feedback it got.
CREATE TABLE findings (
    id             TEXT PRIMARY KEY,
    candidate      TEXT NOT NULL,
    fingerprint    TEXT NOT NULL,
    start_ms       INTEGER NOT NULL,
    end_ms         INTEGER,
    verdict        TEXT NOT NULL,
    severity       TEXT NOT NULL,
    confidence     TEXT NOT NULL,
    title          TEXT NOT NULL,
    data           TEXT NOT NULL,
    case_json      TEXT NOT NULL,
    notified       INTEGER NOT NULL DEFAULT 0,
    feedback       TEXT,
    feedback_note  TEXT,
    feedback_ms    INTEGER,
    updated_ms     INTEGER NOT NULL
);
CREATE INDEX findings_start ON findings (start_ms);
CREATE INDEX findings_fingerprint ON findings (fingerprint, start_ms);
CREATE INDEX findings_open ON findings (end_ms) WHERE end_ms IS NULL;
