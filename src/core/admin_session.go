package core

import (
	"context"
	"time"
)

// AdminSessionStore records which admin sessions were logged out. It is shared
// by all replicas and survives restarts.
type AdminSessionStore interface {
	// Revoke ends a session for good. expiresAt is when the session would have
	// expired on its own; the record is kept at least until then.
	Revoke(ctx context.Context, sessionID string, expiresAt time.Time) error

	// IsRevoked reports whether the session was logged out. On an error the
	// answer is unknown and the caller must refuse access.
	IsRevoked(ctx context.Context, sessionID string) (bool, error)
}
