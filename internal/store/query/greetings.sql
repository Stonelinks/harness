-- name: GetGreeting :one
SELECT id, message FROM greetings WHERE id = ?;
