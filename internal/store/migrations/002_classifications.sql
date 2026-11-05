-- Log template classes from the LLM, by template text: a template keeps its class across restarts and is classified
-- again only when the miner generalises it into new text.
CREATE TABLE classifications (
    template      TEXT PRIMARY KEY,
    class         TEXT NOT NULL,
    model         TEXT NOT NULL,
    prompt        TEXT NOT NULL,
    classified_ms INTEGER NOT NULL
);
