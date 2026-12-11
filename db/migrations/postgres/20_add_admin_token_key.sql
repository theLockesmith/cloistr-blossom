-- +migrate Up
-- The key that tags admin session tokens, shared by all replicas. One row,
-- written by the first replica that needs it. A token without a valid tag is
-- refused before any session lookup.
CREATE TABLE IF NOT EXISTS admin_token_key (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    key TEXT NOT NULL                    -- 32 random bytes, hex
);

-- +migrate Down
DROP TABLE IF EXISTS admin_token_key;
