-- name: SaveEvent :execrows
INSERT INTO events (session, seq, role, body)
VALUES (sqlc.arg(session), sqlc.arg(seq), sqlc.arg(role), sqlc.arg(body))
ON CONFLICT (session, seq) DO UPDATE SET role = excluded.role, body = excluded.body, synced = FALSE
WHERE events.body <> excluded.body OR events.role <> excluded.role;

-- name: PendingEvents :many
SELECT session, seq, role, body FROM events WHERE synced = FALSE ORDER BY session, seq LIMIT 64;

-- name: AcknowledgeEvent :exec
UPDATE events SET synced = TRUE WHERE session = ? AND seq = ? AND role = ? AND body = ?;

-- name: AppendEvent :exec
INSERT INTO events (session, seq, role, body) VALUES (?, ?, ?, ?)
ON CONFLICT (session, seq) DO UPDATE SET body = events.body || excluded.body, synced = FALSE;

-- name: DeleteEvent :exec
DELETE FROM events WHERE session = ? AND seq = ?;
