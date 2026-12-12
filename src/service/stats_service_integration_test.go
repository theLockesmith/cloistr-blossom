//go:build integration

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Other tests share the blobs table, so this one runs in a transaction that
// hides it behind an empty temporary table of the same shape.
func TestStatService_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no integration database")
	}
	tx, err := integrationDB.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.Exec(`CREATE TEMP TABLE blobs (LIKE public.blobs INCLUDING ALL) ON COMMIT DROP`)
	require.NoError(t, err)
	checkStatService(t, tx)
}
