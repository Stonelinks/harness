-- name: CreateSession :exec
INSERT INTO sessions (id, provider, dir, title, model, effort, yolo, native, updated, parent_session_id, host, title_source)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetSession :one
SELECT * FROM sessions WHERE id = ?;

-- name: SetSessionNativeID :exec
UPDATE sessions SET native = ? WHERE id = ?;

-- name: SetSessionTranscript :exec
UPDATE sessions SET native = ?, path = ? WHERE id = ?;

-- name: TouchSession :exec
UPDATE sessions SET updated = ? WHERE id = ?;

-- name: SetFallbackTitle :exec
UPDATE sessions SET title = ? WHERE id = ? AND title_source = '';

-- name: SetProviderTitle :exec
UPDATE sessions SET title = ?, title_source = 'provider' WHERE id = ? AND title_source IN ('', 'provider');

-- name: SetCustomTitle :exec
UPDATE sessions SET title = ?, title_source = 'custom' WHERE id = ? AND title_source <> 'explicit';
