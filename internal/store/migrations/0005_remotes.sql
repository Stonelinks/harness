-- +goose Up
-- The machines `harness remote setup` has provisioned from here.
CREATE TABLE remotes (
    dest TEXT PRIMARY KEY, -- the ssh destination as given
    ssh_args TEXT NOT NULL, -- JSON array of the extra ssh flags it needs
    set_up_at INTEGER NOT NULL -- Unix milliseconds of the latest setup
);

-- +goose Down
DROP TABLE remotes;
