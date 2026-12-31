-- name: SaveTraceEvent :exec
INSERT INTO trace_events (session, source, seq, payload)
VALUES (?, ?, ?, ?)
ON CONFLICT (session, source, seq) DO UPDATE SET payload = excluded.payload
WHERE trace_events.payload <> excluded.payload;
