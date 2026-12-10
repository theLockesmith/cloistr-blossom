//go:build integration

package service

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdminSessionStore_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no integration database")
	}
	raw, err := os.ReadFile("../../db/migrations/postgres/19_add_revoked_admin_sessions.sql")
	require.NoError(t, err)
	_, err = integrationDB.Exec(strings.SplitN(string(raw), "-- +migrate Down", 2)[0])
	require.NoError(t, err)
	checkAdminSessionStore(t, integrationDB)
}
