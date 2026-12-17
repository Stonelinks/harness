-- +goose Up
CREATE TABLE sessions (
    id TEXT PRIMARY KEY NOT NULL,
    provider TEXT NOT NULL,
    dir TEXT NOT NULL,
    title TEXT NOT NULL,
    model TEXT NOT NULL,
    effort TEXT NOT NULL,
    yolo BOOLEAN NOT NULL,
    native TEXT NOT NULL,
    path TEXT NOT NULL DEFAULT '',
    updated INTEGER NOT NULL
);

CREATE TABLE events (
    session TEXT NOT NULL REFERENCES sessions(id),
    seq INTEGER NOT NULL,
    role TEXT NOT NULL,
    body TEXT NOT NULL,
    synced BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (session, seq)
);

CREATE INDEX pending_events ON events(session, seq) WHERE synced = FALSE;

CREATE TABLE acp_resume (
    session TEXT PRIMARY KEY NOT NULL REFERENCES sessions(id),
    path TEXT NOT NULL,
    native_count INTEGER NOT NULL,
    next_seq INTEGER NOT NULL
);

-- +goose Down
DROP TABLE acp_resume;
DROP TABLE events;
DROP TABLE sessions;
