package service

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// revokedSessionGrace keeps a record past the session's expiry, so a replica
// whose clock runs behind still finds it.
const revokedSessionGrace = time.Hour

type adminSessionStore struct {
	queries *db.Queries
	log     *zap.Logger
}

// NewAdminSessionStore returns a core.AdminSessionStore on the database.
func NewAdminSessionStore(queries *db.Queries, log *zap.Logger) core.AdminSessionStore {
	return &adminSessionStore{queries: queries, log: log}
}

func (s *adminSessionStore) Revoke(ctx context.Context, sessionID string, expiresAt time.Time) error {
	if err := s.queries.RevokeAdminSession(ctx, db.RevokeAdminSessionParams{
		SessionID: sessionID,
		ExpiresAt: expiresAt.Unix(),
	}); err != nil {
		return fmt.Errorf("revoke admin session: %w", err)
	}
	// Logouts are the only writes, so clearing old records here bounds the
	// table. The logout is already recorded; a failed cleanup does not undo it.
	if err := s.queries.DeleteExpiredRevokedAdminSessions(ctx, time.Now().Add(-revokedSessionGrace).Unix()); err != nil {
		s.log.Warn("clean up expired admin session records", zap.Error(err))
	}
	return nil
}

func (s *adminSessionStore) IsRevoked(ctx context.Context, sessionID string) (bool, error) {
	n, err := s.queries.CountRevokedAdminSession(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("look up admin session: %w", err)
	}
	return n > 0, nil
}
