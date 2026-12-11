//go:build integration

package service

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

func createAdminSessionsTable(t *testing.T) {
	t.Helper()
	if integrationDB == nil {
		t.Skip("no integration database")
	}
	for _, name := range []string{"19_add_admin_sessions.sql", "20_add_admin_token_key.sql"} {
		raw, err := os.ReadFile("../../db/migrations/postgres/" + name)
		require.NoError(t, err)
		_, err = integrationDB.Exec(strings.SplitN(string(raw), "-- +migrate Down", 2)[0])
		require.NoError(t, err)
	}
}

func TestAdminSessionStore_Postgres(t *testing.T) {
	createAdminSessionsTable(t)
	checkAdminSessionStore(t, integrationDB)
}

// A paused Postgres keeps its connections open and never answers.
func TestAdminSessionStore_FrozenPostgres(t *testing.T) {
	createAdminSessionsTable(t)
	database, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	require.NoError(t, database.Ping()) // leaves an open connection to reuse
	store := NewAdminSessionStore(db.New(database), zap.NewNop())

	out, err := exec.Command("docker", "pause", gcIntegrationContainerName).CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() {
		out, err := exec.Command("docker", "unpause", gcIntegrationContainerName).CombinedOutput()
		require.NoError(t, err, string(out))
		database.Close()
	})

	ctx := context.Background()
	for name, call := range map[string]func() error{
		"get": func() error { _, err := store.Get(ctx, "x"); return err },
		"end": func() error { return store.End(ctx, "x") },
		"create": func() error {
			_, err := store.Create(ctx, "x", "x", core.AdminSession{ExpiresAt: time.Now().Add(time.Hour)})
			return err
		},
	} {
		start := time.Now()
		require.ErrorIs(t, call(), context.DeadlineExceeded, name)
		require.Less(t, time.Since(start), adminSessionStoreTimeout+2*time.Second, name)
	}
}
