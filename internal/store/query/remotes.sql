-- name: SaveRemote :exec
INSERT INTO remotes (dest, ssh_args, set_up_at) VALUES (?, ?, ?)
ON CONFLICT (dest) DO UPDATE SET ssh_args = excluded.ssh_args, set_up_at = excluded.set_up_at;

-- name: ListRemotes :many
SELECT dest, ssh_args, set_up_at FROM remotes ORDER BY dest;

-- name: DeleteRemote :execrows
DELETE FROM remotes WHERE dest = ?;
