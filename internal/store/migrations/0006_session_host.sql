-- +goose Up
-- The ssh destination a delegation ran on; empty for this machine.
ALTER TABLE sessions ADD COLUMN host TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN host;
