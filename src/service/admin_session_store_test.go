package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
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

	// Every caller, also concurrent ones and another store on the same
	// database, gets the same token key.
	keys := make([][]byte, 8)
	var keyWG sync.WaitGroup
	for i := range keys {
		keyWG.Add(1)
		go func(i int) {
			defer keyWG.Done()
			k, err := NewAdminSessionStore(db.New(database), zap.NewNop()).TokenKey(ctx)
			require.NoError(t, err)
			keys[i] = k
		}(i)
	}
	keyWG.Wait()
	again, err := store.TokenKey(ctx)
	require.NoError(t, err)
	require.Len(t, again, 32)
	for _, k := range keys {
		require.Equal(t, again, k)
	}
	now := time.Now()
	id := func(s string) string { return fmt.Sprintf("%s-%d", s, now.UnixNano()) }
	live := core.AdminSession{Pubkey: "pk", ExpiresAt: time.Unix(now.Add(24*time.Hour).Unix(), 0)}
	create := func(token, event string, s core.AdminSession, want bool) {
		t.Helper()
		got, err := store.Create(ctx, id(token), id(event), s)
		require.NoError(t, err)
		require.Equal(t, want, got, token)
	}
	want := func(token string, session *core.AdminSession) {
		t.Helper()
		got, err := store.Get(ctx, id(token))
		require.NoError(t, err)
		require.Equal(t, session, got, token)
	}

	want("a", nil)
	create("a", "event-a", live, true)
	create("b", "event-b", live, true)
	create("a2", "event-a", live, false)
	want("a", &live)
	want("a2", nil)

	require.NoError(t, store.End(ctx, id("a")))
	require.NoError(t, store.End(ctx, id("a")), "twice")
	require.NoError(t, store.End(ctx, id("unknown")))
	want("a", nil)
	want("b", &live)
	create("a3", "event-a", live, false) // used, though its session has ended

	create("old", "event-old", core.AdminSession{Pubkey: "pk", ExpiresAt: now.Add(-time.Minute)}, true)
	want("old", nil)
	var rows int
	require.NoError(t, database.QueryRow(`SELECT COUNT(*) FROM admin_sessions WHERE token_hash = $1`, id("old")).Scan(&rows))
	require.Zero(t, rows, "expired rows are removed")

	const n = 16
	var created atomic.Int32
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			ok, err := store.Create(ctx, id(fmt.Sprint("raced", i)), id("event-raced"), live)
			errs[i] = err
			if ok {
				created.Add(1)
			}
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	require.EqualValues(t, 1, created.Load(), "one concurrent login wins")
}
