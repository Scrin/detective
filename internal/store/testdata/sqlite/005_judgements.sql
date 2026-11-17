-- Earlier judgements of findings: when signals join a candidate after its verdict, it's judged again, and the
-- judgement it had moves here, with its case and the feedback it got. The findings row holds the current one.
CREATE TABLE judgements (
    finding        TEXT NOT NULL,
    seq            INTEGER NOT NULL,
    data           TEXT NOT NULL,
    case_json      TEXT NOT NULL,
    feedback       TEXT,
    feedback_note  TEXT,
    feedback_ms    INTEGER,
    replaced_ms    INTEGER NOT NULL,
    PRIMARY KEY (finding, seq)
);
