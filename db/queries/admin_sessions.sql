-- name: RevokeAdminSession :exec
INSERT INTO revoked_admin_sessions(session_id, expires_at)
VALUES ($1, $2)
ON CONFLICT (session_id) DO NOTHING;

-- name: CountRevokedAdminSession :one
SELECT COUNT(*)
FROM revoked_admin_sessions
WHERE session_id = $1;

-- name: DeleteExpiredRevokedAdminSessions :exec
DELETE FROM revoked_admin_sessions
WHERE expires_at < $1;
