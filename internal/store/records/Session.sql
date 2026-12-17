-- name: CreateSession :exec
INSERT INTO sessions (id, provider, dir, title, model, effort, yolo, native, updated, parent_session_id, host)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetSession :one
SELECT * FROM sessions WHERE id = ?;

-- name: SetSessionNativeID :exec
UPDATE sessions SET native = ? WHERE id = ?;

-- name: SetSessionTranscript :exec
UPDATE sessions SET native = ?, path = ? WHERE id = ?;

-- name: UpdateSessionTitleAndTime :exec
UPDATE sessions SET title = COALESCE(NULLIF(CAST(sqlc.arg(title) AS TEXT), ''), title), updated = sqlc.arg(updated)
WHERE id = sqlc.arg(id);
