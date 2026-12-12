package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

func TestStatService_SQLite(t *testing.T) {
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/s.sqlite3"}, "../../db/migrations")
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	checkStatService(t, database)
}

// checkStatService also runs on Postgres, in the integration tests. dbtx must
// start with no blobs.
func checkStatService(t *testing.T, dbtx db.DBTX) {
	t.Helper()
	ctx := context.Background()
	svc, err := NewStatService(db.New(dbtx))
	require.NoError(t, err)

	got, err := svc.Get(ctx)
	require.NoError(t, err, "a server with no blobs")
	require.Equal(t, &core.Stats{}, got)

	for _, b := range []struct {
		pubkey, hash string
		size         int64
	}{
		{"pk-a", "hash-1", 10},
		{"pk-a", "hash-2", 20},
		{"pk-b", "hash-3", 5},
	} {
		_, err := dbtx.ExecContext(ctx,
			`INSERT INTO blobs (pubkey, hash, type, size, blob, created) VALUES ($1, $2, 'text/plain', $3, $4, 1)`,
			b.pubkey, b.hash, b.size, []byte{0})
		require.NoError(t, err)
	}

	got, err = svc.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, &core.Stats{BytesStored: 35, BlobCount: 3, PubkeyCount: 2}, got)
}
