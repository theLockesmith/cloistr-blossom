-- +migrate Up
-- Admin login sessions, shared by all replicas. A row stays until the session
-- expires, also after a logout: it records that its login event was used.
CREATE TABLE IF NOT EXISTS admin_sessions (
    token_hash TEXT PRIMARY KEY,         -- SHA-256 of the session token, hex
    login_event TEXT NOT NULL UNIQUE,    -- Id of the signed event that opened the session
    pubkey TEXT NOT NULL,
    expires_at BIGINT NOT NULL,          -- Unix timestamp
    logged_out_at BIGINT                 -- Unix timestamp, NULL while logged in
);

CREATE INDEX IF NOT EXISTS idx_admin_sessions_expires ON admin_sessions(expires_at);

-- +migrate Down
DROP TABLE IF EXISTS admin_sessions;
