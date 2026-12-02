package service

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// POST /batch/download is unauthenticated. It accepted 100 hashes with
// repeats and built the whole archive in memory before sending a byte, so one
// request naming a 100 MB blob 100 times made the server hold ~10 GB.

func batchDownloadFixture(t *testing.T, conf core.BatchConfig, files map[string][]byte) (core.BlobStorage, storage.StorageBackend) {
	t.Helper()
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/batchbounds.sqlite3"},
		"../../db/migrations",
	)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	store, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	blobs, err := NewBlobService(database, db.New(database), store, nil, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	const pubkey = "0000000000000000000000000000000000000000000000000000000000000001"
	for h, data := range files {
		_, err := blobs.Save(context.Background(), pubkey, h, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeNone)
		require.NoError(t, err)
	}
	return blobs, store
}

func newBatch(t *testing.T, blobs core.BlobStorage, store storage.StorageBackend, conf core.BatchConfig) core.BatchService {
	t.Helper()
	svc, err := NewBatchService(blobs, store, nil, nil, nil, conf, "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	return svc
}

func zipEntries(t *testing.T, rc io.ReadCloser) []string {
	t.Helper()
	archive, err := io.ReadAll(rc)
	rc.Close()
	require.NoError(t, err)
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	return names
}

func TestBatchDownload_RepeatedHashesAreFetchedOnce(t *testing.T) {
	const h = "0000000000000000000000000000000000000000000000000000000000000b01"
	blobs, store := batchDownloadFixture(t, core.DefaultBatchConfig(), map[string][]byte{h: []byte("one copy")})
	svc := newBatch(t, blobs, store, core.DefaultBatchConfig())

	rc, resp, err := svc.Download(context.Background(), &core.BatchDownloadRequest{Hashes: []string{h, h, h}})
	require.NoError(t, err)
	require.Equal(t, 1, resp.FileCount)
	require.Len(t, zipEntries(t, rc), 1)
}

func TestBatchDownload_RefusesOverByteCap(t *testing.T) {
	files := map[string][]byte{
		"0000000000000000000000000000000000000000000000000000000000000b11": bytes.Repeat([]byte("a"), 600),
		"0000000000000000000000000000000000000000000000000000000000000b12": bytes.Repeat([]byte("b"), 600),
	}
	conf := core.DefaultBatchConfig()
	conf.MaxDownloadBytes = 1000
	blobs, store := batchDownloadFixture(t, conf, files)
	svc := newBatch(t, blobs, store, conf)

	var hashes []string
	for h := range files {
		hashes = append(hashes, h)
	}
	_, _, err := svc.Download(context.Background(), &core.BatchDownloadRequest{Hashes: hashes})
	require.ErrorIs(t, err, core.ErrBatchTooLarge)
}

// gatedBlobs blocks content reads after the first until release is closed, so
// a test can tell whether Download returns before every blob is loaded.
type gatedBlobs struct {
	core.BlobStorage
	release chan struct{}
	reads   chan string
}

func (g *gatedBlobs) GetFromHash(ctx context.Context, hash string) (*core.Blob, error) {
	select {
	case g.reads <- hash:
	default:
	}
	if len(g.reads) > 1 {
		<-g.release
	}
	return g.BlobStorage.GetFromHash(ctx, hash)
}

func TestBatchDownload_StreamsInsteadOfBuffering(t *testing.T) {
	files := map[string][]byte{}
	var hashes []string
	for i := 0; i < 3; i++ {
		h := fmt.Sprintf("%064x", 0xb20+i)
		files[h] = []byte(h)
		hashes = append(hashes, h)
	}
	blobs, store := batchDownloadFixture(t, core.DefaultBatchConfig(), files)
	gated := &gatedBlobs{BlobStorage: blobs, release: make(chan struct{}), reads: make(chan string, 10)}
	t.Cleanup(func() {
		select {
		case <-gated.release:
		default:
			close(gated.release)
		}
	})
	svc := newBatch(t, gated, store, core.DefaultBatchConfig())

	type result struct {
		rc  io.ReadCloser
		err error
	}
	done := make(chan result, 1)
	go func() {
		rc, _, err := svc.Download(context.Background(), &core.BatchDownloadRequest{Hashes: hashes})
		done <- result{rc, err}
	}()

	select {
	case r := <-done:
		require.NoError(t, r.err)
		close(gated.release)
		require.Len(t, zipEntries(t, r.rc), 3)
	case <-time.After(3 * time.Second):
		t.Fatal("Download loaded every blob before returning: the archive is built in memory, not streamed")
	}
}
