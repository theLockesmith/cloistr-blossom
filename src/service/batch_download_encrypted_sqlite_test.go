package service

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// Batch download fetched each blob through GetFromHash, which decrypts, then
// ignored those bytes and copied the raw stored object into the archive. For
// a server-encrypted blob -- every default upload in production -- the
// archive held ciphertext.
func TestBatchDownload_ServerEncryptedBlobsArePlaintext(t *testing.T) {
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/batchdl.sqlite3"},
		"../../db/migrations",
	)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	store, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	blobs, err := NewBlobService(database, db.New(database), store, mustEncryptor(t, testKeyA), "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	svc, err := NewBatchService(blobs, store, nil, nil, nil, core.DefaultBatchConfig(), "http://test.invalid", zap.NewNop())
	require.NoError(t, err)

	ctx := context.Background()
	const pubkey = "0000000000000000000000000000000000000000000000000000000000000001"
	const hash = "00000000000000000000000000000000000000000000000000000000000000f1"
	data := []byte("what the user uploaded")
	_, err = blobs.Save(ctx, pubkey, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
	require.NoError(t, err)

	for _, format := range []string{"zip", "tar", "tar.gz"} {
		t.Run(format, func(t *testing.T) {
			rc, resp, err := svc.Download(ctx, &core.BatchDownloadRequest{Hashes: []string{hash}, Format: format})
			require.NoError(t, err)
			require.NotNil(t, rc, "async job instead of a stream: %+v", resp)
			archive, err := io.ReadAll(rc)
			rc.Close()
			require.NoError(t, err)
			require.Equal(t, string(data), string(firstArchiveEntry(t, format, archive)))
		})
	}
}

func firstArchiveEntry(t *testing.T, format string, archive []byte) []byte {
	t.Helper()
	if format == "zip" {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		require.NoError(t, err)
		require.NotEmpty(t, zr.File)
		f, err := zr.File[0].Open()
		require.NoError(t, err)
		defer f.Close()
		out, err := io.ReadAll(f)
		require.NoError(t, err)
		return out
	}
	var r io.Reader = bytes.NewReader(archive)
	if strings.HasSuffix(format, ".gz") {
		gz, err := gzip.NewReader(r)
		require.NoError(t, err)
		r = gz
	}
	tr := tar.NewReader(r)
	_, err := tr.Next()
	require.NoError(t, err)
	out, err := io.ReadAll(tr)
	require.NoError(t, err)
	return out
}
