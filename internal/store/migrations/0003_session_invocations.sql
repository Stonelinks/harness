-- +goose Up
-- A delegation can cross hosts, so its parent may live in a different history database.
ALTER TABLE sessions ADD COLUMN parent_session_id TEXT;
CREATE INDEX sessions_by_parent ON sessions(parent_session_id) WHERE parent_session_id IS NOT NULL;

CREATE TABLE invocations (
    id INTEGER PRIMARY KEY,
    session TEXT NOT NULL REFERENCES sessions(id),
    kind TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    finished_at INTEGER,
    outcome TEXT,
    exit_code INTEGER
);
CREATE INDEX invocations_by_session ON invocations(session, id);

-- +goose Down
DROP TABLE invocations;
DROP INDEX sessions_by_parent;
ALTER TABLE sessions DROP COLUMN parent_session_id;
