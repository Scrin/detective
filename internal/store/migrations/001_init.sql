-- Detective's store. Times are timestamptz. JSON documents are jsonb, written by the store with the escape \u0000
-- replaced, as jsonb can't hold it. Text that came from logs is cleaned of NUL bytes and invalid UTF-8 first.

-- Candidates: signals grouped into one possible problem, with the Grafana annotation that shows it.
CREATE TABLE candidates (
    id            text PRIMARY KEY,
    short_id      text NOT NULL,
    fingerprint   text NOT NULL,
    start_at      timestamptz NOT NULL,
    end_at        timestamptz,
    critical      boolean NOT NULL DEFAULT false,
    title         text NOT NULL,
    data          jsonb NOT NULL,
    annotation_id bigint,
    updated_at    timestamptz NOT NULL
);
CREATE INDEX candidates_start ON candidates (start_at);
CREATE INDEX candidates_fingerprint ON candidates (fingerprint, start_at);
CREATE INDEX candidates_open ON candidates (end_at) WHERE end_at IS NULL;
CREATE INDEX candidates_short ON candidates (short_id);

-- The log template catalogue, and the keys of templates seen in each scope.
CREATE TABLE templates (
    id       bigint PRIMARY KEY,
    template text NOT NULL,
    path     jsonb NOT NULL,
    count    bigint NOT NULL
);

CREATE TABLE known_templates (
    key text PRIMARY KEY
);

-- Named times, such as how far evaluation got.
CREATE TABLE cursors (
    name text PRIMARY KEY,
    t    timestamptz NOT NULL
);

-- Log template classes from the LLM, by template text: a template keeps its class across restarts and is classified
-- again only when the miner generalises it into new text.
CREATE TABLE classifications (
    template      text PRIMARY KEY,
    class         text NOT NULL,
    model         text NOT NULL,
    prompt        text NOT NULL,
    classified_at timestamptz NOT NULL
);

-- Findings: the LLM's verdict on a candidate, the case behind it (evidence, transcript), and the feedback it got. A
-- finding's ID is its candidate's.
CREATE TABLE findings (
    id            text PRIMARY KEY,
    short_id      text NOT NULL,
    candidate     text NOT NULL,
    fingerprint   text NOT NULL,
    start_at      timestamptz NOT NULL,
    end_at        timestamptz,
    verdict       text NOT NULL,
    severity      text NOT NULL,
    confidence    text NOT NULL,
    title         text NOT NULL,
    data          jsonb NOT NULL,
    case_json     jsonb,
    notified      boolean NOT NULL DEFAULT false,
    feedback      text,
    feedback_note text,
    feedback_at   timestamptz,
    updated_at    timestamptz NOT NULL
);
CREATE INDEX findings_start ON findings (start_at);
CREATE INDEX findings_fingerprint ON findings (fingerprint, start_at);
CREATE INDEX findings_open ON findings (end_at) WHERE end_at IS NULL;
CREATE INDEX findings_short ON findings (short_id);

-- Earlier judgements of findings: when signals join a candidate after its verdict, it's judged again, and the
-- judgement it had moves here, with its case and the feedback it got. The findings row holds the current one.
CREATE TABLE judgements (
    finding       text NOT NULL REFERENCES findings (id) ON DELETE CASCADE,
    seq           integer NOT NULL,
    data          jsonb NOT NULL,
    case_json     jsonb,
    feedback      text,
    feedback_note text,
    feedback_at   timestamptz,
    replaced_at   timestamptz NOT NULL,
    PRIMARY KEY (finding, seq)
);

-- State a restart needs not to read again: each signal's baseline history and the log intake's usual rates, saved
-- with the fingerprint of the settings they were made with. Losing them costs a full read of the history.
CREATE TABLE snapshots (
    name        text PRIMARY KEY,
    fingerprint text NOT NULL,
    until_at    timestamptz NOT NULL,
    saved_at    timestamptz NOT NULL,
    data        bytea NOT NULL
);
