-- State a restart needs not to read again: each signal's baseline history and the log intake's usual rates, saved
-- with the fingerprint of the settings they were made with. Losing them costs a full read of the history.
CREATE TABLE snapshots (
    name        TEXT PRIMARY KEY,
    fingerprint TEXT NOT NULL,
    until_ms    INTEGER NOT NULL,
    saved_ms    INTEGER NOT NULL,
    data        BLOB NOT NULL
);
