-- Where each modelled series stood at the last stop (metricml): its previous sample, its run of recent values and its
-- state, so the next start goes on from it without reading history. Written at a graceful stop, read and emptied by
-- the start after it; when it was written is the cursor metricml_positions.
CREATE TABLE metricml_positions (
    key  text PRIMARY KEY,
    data bytea NOT NULL
);
