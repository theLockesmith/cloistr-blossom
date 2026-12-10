-- +migrate Up
-- Admin sessions that were logged out. Every replica checks this table, so a
-- logout holds on all of them and across restarts. A row is needed only until
-- the session would have expired on its own.
CREATE TABLE IF NOT EXISTS revoked_admin_sessions (
    session_id TEXT PRIMARY KEY,         -- Random session id, not the token
    expires_at BIGINT NOT NULL           -- Unix timestamp the session expires
);

CREATE INDEX IF NOT EXISTS idx_revoked_admin_sessions_expires ON revoked_admin_sessions(expires_at);

-- +migrate Down
DROP TABLE IF EXISTS revoked_admin_sessions;
