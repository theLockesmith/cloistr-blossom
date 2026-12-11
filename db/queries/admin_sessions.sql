-- name: CreateAdminSession :execrows
INSERT INTO admin_sessions(token_hash, login_event, pubkey, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (login_event) DO NOTHING;

-- name: GetAdminSession :one
SELECT pubkey, expires_at
FROM admin_sessions
WHERE token_hash = $1 AND logged_out_at IS NULL;

-- name: EndAdminSession :exec
UPDATE admin_sessions
SET logged_out_at = $2
WHERE token_hash = $1 AND logged_out_at IS NULL;

-- name: DeleteExpiredAdminSessions :exec
DELETE FROM admin_sessions
WHERE expires_at < $1;

-- name: InsertAdminTokenKey :exec
INSERT INTO admin_token_key(id, key) VALUES (1, $1)
ON CONFLICT (id) DO NOTHING;

-- name: GetAdminTokenKey :one
SELECT key FROM admin_token_key WHERE id = 1;
