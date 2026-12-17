-- +goose Up
CREATE TABLE trace_events (
    session TEXT NOT NULL REFERENCES sessions(id),
    source TEXT NOT NULL,
    seq INTEGER NOT NULL,
    payload BLOB NOT NULL,
    PRIMARY KEY (session, source, seq)
);

-- +goose Down
DROP TABLE trace_events;
