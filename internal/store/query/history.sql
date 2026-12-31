-- name: SessionDetails :one
SELECT CAST(json_object(
    'id', s.id, 'provider', s.provider, 'title', s.title, 'parent_session_id', s.parent_session_id, 'host', s.host,
    'children', json((SELECT json_group_array(id) FROM (
        SELECT id FROM sessions WHERE parent_session_id = s.id ORDER BY updated, id
    ) AS children)),
    'invocations', json((SELECT json_group_array(json_object(
        'kind', kind, 'started_at', started_at, 'finished_at', finished_at, 'outcome', outcome, 'exit_code', exit_code
    )) FROM (SELECT kind, started_at, finished_at, outcome, exit_code FROM invocations WHERE session = s.id ORDER BY id) AS runs)),
    'transcript', json((SELECT json_group_array(json_object('role', role, 'body', body)) FROM (
        SELECT role, body FROM events WHERE session = s.id ORDER BY seq
    ) AS transcript))
) AS TEXT) AS detail FROM sessions AS s WHERE s.id = ?;

-- name: IsNative :one
SELECT CAST(COALESCE((
    SELECT kind IN ('run', 'tui', 'resume')
    FROM invocations WHERE session = sqlc.arg(session) ORDER BY id LIMIT 1
), 0) AS INTEGER) AS native;

-- name: NativeTruncated :one
SELECT CAST(
    EXISTS(SELECT 1 FROM events WHERE events.session = sqlc.arg(session) AND events.seq >= sqlc.arg(event_count))
    OR EXISTS(SELECT 1 FROM trace_events WHERE trace_events.session = sqlc.arg(session) AND source = sqlc.arg(source) AND trace_events.seq > sqlc.arg(last_trace))
    AS INTEGER) AS truncated;

-- name: SearchSessions :many
SELECT id, provider, host, dir AS directory, title, updated, excerpt AS "match"
FROM (
    SELECT s.id, s.provider, s.host, s.dir, s.title, s.updated, CAST(COALESCE((
        SELECT substr(body, max(1, instr(lower(body), lower(sqlc.arg(term))) - 30), 140)
        FROM events
        WHERE session = s.id AND sqlc.arg(term) <> '' AND instr(lower(body), lower(sqlc.arg(term))) > 0
        ORDER BY seq LIMIT 1
    ), '') AS TEXT) AS excerpt
    FROM sessions AS s
) AS history
WHERE instr(lower(title || ' ' || dir || ' ' || provider || ' ' || host), lower(sqlc.arg(term))) > 0 OR excerpt <> ''
ORDER BY updated DESC, id;

-- name: AttachACPResume :exec
INSERT INTO acp_resume (session, path, native_count, next_seq)
SELECT sqlc.arg(session), sqlc.arg(path), sqlc.arg(native_count), COALESCE(MAX(seq) + 1, 0)
FROM events WHERE session = sqlc.arg(session)
ON CONFLICT (session) DO NOTHING;

-- name: GetACPResume :one
SELECT * FROM acp_resume WHERE session = ?;

-- name: FirstUserMessage :one
SELECT CAST(COALESCE((
    SELECT body FROM events WHERE session = ? AND role = 'user' ORDER BY seq LIMIT 1
), '') AS TEXT) AS body;

-- name: NextSeqs :one
SELECT
    CAST((SELECT COALESCE(MAX(seq) + 1, 0) FROM events WHERE events.session = sqlc.arg(session)) AS INTEGER) AS event,
    CAST((SELECT COALESCE(MAX(seq) + 1, 0) FROM trace_events WHERE trace_events.session = sqlc.arg(session) AND source = 'acp') AS INTEGER) AS trace;
