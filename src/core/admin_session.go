package core

import (
	"context"
	"time"
)

// AdminSession is a logged-in admin session.
type AdminSession struct {
	Pubkey    string
	ExpiresAt time.Time
}

// AdminSessionStore holds the admin sessions. It is shared by all replicas and
// survives restarts. It never sees a session token, only its hash. Every call
// returns within a short time limit, with an error if the store did not answer;
// the caller must then refuse access.
type AdminSessionStore interface {
	// Create opens a session with a login event and reports whether it did. It
	// does not if the event already opened one, even one that has ended. The
	// event is remembered until the session expires, so a session must outlive
	// the time its login event is accepted.
	Create(ctx context.Context, tokenHash, loginEvent string, session AdminSession) (bool, error)

	// Get returns the session, or nil if there is none or it was logged out or
	// has expired.
	Get(ctx context.Context, tokenHash string) (*AdminSession, error)

	// End logs the session out. Ending one that does not exist is not an error.
	End(ctx context.Context, tokenHash string) error

	// TokenKey returns the key that tags session tokens, the same on every
	// replica and after restarts. The first call on a new database makes it.
	TokenKey(ctx context.Context) ([]byte, error)
}
