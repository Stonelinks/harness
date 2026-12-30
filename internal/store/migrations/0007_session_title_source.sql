-- +goose Up
-- Empty: from the first prompt. Otherwise provider (generated there), custom
-- (renamed there) or explicit (--title), each kept over the ones before it.
ALTER TABLE sessions ADD COLUMN title_source TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN title_source;
