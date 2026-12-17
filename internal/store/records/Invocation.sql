-- name: StartInvocation :execlastid
INSERT INTO invocations (session, kind, started_at) VALUES (?, ?, ?);

-- name: FinishInvocation :exec
UPDATE invocations SET finished_at = ?, outcome = ?, exit_code = ? WHERE id = ? AND finished_at IS NULL;
