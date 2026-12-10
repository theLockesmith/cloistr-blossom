package service

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
)

func TestAdminSessionStore_SQLite(t *testing.T) {
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/s.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	checkAdminSessionStore(t, database)
}

// checkAdminSessionStore also runs on Postgres, in the integration tests.
func checkAdminSessionStore(t *testing.T, database *sql.DB) {
	t.Helper()
	ctx := context.Background()
	store := NewAdminSessionStore(db.New(database), zap.NewNop())
	now := time.Now()
	id := func(s string) string { return fmt.Sprintf("%s-%d", s, now.UnixNano()) }
	want := func(s string, revoked bool) {
		t.Helper()
		got, err := store.IsRevoked(ctx, id(s))
		require.NoError(t, err)
		require.Equal(t, revoked, got, s)
	}

	want("live", false)
	require.NoError(t, store.Revoke(ctx, id("live"), now.Add(24*time.Hour)))
	require.NoError(t, store.Revoke(ctx, id("live"), now.Add(24*time.Hour)), "twice")
	require.NoError(t, store.Revoke(ctx, id("just-expired"), now.Add(-time.Minute)))
	require.NoError(t, store.Revoke(ctx, id("long-expired"), now.Add(-2*revokedSessionGrace)))

	// Each Revoke clears what is past its grace period and nothing else.
	want("live", true)
	want("just-expired", true)
	want("long-expired", false)
	want("other", false)
}
