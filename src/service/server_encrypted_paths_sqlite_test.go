package service

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// plaintextBlobs reports every blob as stored unencrypted, for tests that put
// bytes straight into storage with no database row.
type plaintextBlobs struct{ core.BlobStorage }

func (plaintextBlobs) GetDescriptor(_ context.Context, hash string) (*core.Blob, error) {
	return &core.Blob{Sha256: hash, EncryptionMode: core.EncryptionModeNone}, nil
}

// serverEncryptedFixture stores data through a blob service holding a master
// key, so the storage object is ciphertext, and returns that service and storage.
func serverEncryptedFixture(t *testing.T, hash string, data []byte) (core.BlobStorage, storage.StorageBackend) {
	t.Helper()
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/paths.sqlite3"},
		"../../db/migrations",
	)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	store, err := storage.NewLocalStorage(t.TempDir())
	require.NoError(t, err)
	blobs, err := NewBlobService(database, db.New(database), store, mustEncryptor(t, testKeyA), "http://test.invalid", zap.NewNop())
	require.NoError(t, err)
	const pubkey = "0000000000000000000000000000000000000000000000000000000000000001"
	saved, err := blobs.Save(context.Background(), pubkey, hash, "", int64(len(data)), "image/png", data, 1, core.EncryptionModeNone)
	require.NoError(t, err)
	require.Equal(t, core.EncryptionModeServer, saved.EncryptionMode)
	return blobs, store
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for x := 0; x < 64; x++ {
		for y := 0; y < 48; y++ {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), 100, 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

// Thumbnails read the raw storage object, which for a server-encrypted image
// is ciphertext, so every thumbnail of an encrypted image failed.
func TestGetThumbnail_ServerEncryptedImageIsDecrypted(t *testing.T) {
	const hash = "0000000000000000000000000000000000000000000000000000000000000e01"
	blobs, store := serverEncryptedFixture(t, hash, testPNG(t))
	media, err := NewMediaService(blobs, store, nil, DefaultMediaConfig(), zap.NewNop())
	require.NoError(t, err)

	thumb, err := media.GetThumbnail(context.Background(), hash, 16, 16)
	require.NoError(t, err)
	_, _, err = image.Decode(bytes.NewReader(thumb.Data))
	require.NoError(t, err, "thumbnail is not an image")
}

// Torrent generation hashed the raw storage object. For a server-encrypted
// blob that publishes piece hashes of ciphertext, and a web seed would serve
// plaintext that does not match them. It must refuse instead.
func TestGenerateTorrent_RefusesServerEncryptedBlob(t *testing.T) {
	const hash = "0000000000000000000000000000000000000000000000000000000000000e02"
	blobs, store := serverEncryptedFixture(t, hash, []byte("encrypted at rest"))
	torrents := NewTorrentService(blobs, store, nil, zap.NewNop())

	_, _, err := torrents.GenerateTorrent(context.Background(), hash, &core.TorrentConfig{})
	require.ErrorIs(t, err, core.ErrBlobServerEncrypted)
}

// IPFS pinning read the raw storage object, so pinning a server-encrypted
// blob would publish its ciphertext to IPFS as the content. It must refuse
// before reading storage or calling the pinning service.
func TestPinBlob_RefusesServerEncryptedBlob(t *testing.T) {
	const hash = "0000000000000000000000000000000000000000000000000000000000000e03"
	blobs, store := serverEncryptedFixture(t, hash, []byte("encrypted at rest"))

	var adds atomic.Int32
	pinSvc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			adds.Add(1)
		}
		http.Error(w, "test pinning service", http.StatusInternalServerError)
	}))
	t.Cleanup(pinSvc.Close)

	ipfs, err := NewIPFSService(blobs, store, nil, &config.IPFSConfig{
		Enabled: true, Endpoint: pinSvc.URL, BearerToken: "test", GatewayURL: "https://gw.invalid/ipfs/",
	}, zap.NewNop())
	require.NoError(t, err)
	require.True(t, ipfs.IsConfigured())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = ipfs.PinBlob(ctx, hash, "")
	require.ErrorIs(t, err, core.ErrBlobServerEncrypted)
	require.Zero(t, adds.Load(), "asked the pinning service to pin ciphertext")
}

// Transcoding read the raw storage object, so it would hand ffmpeg the
// ciphertext; decrypting instead would leave plaintext HLS segments at rest.
// It must refuse a server-encrypted blob.
func TestStartTranscode_RefusesServerEncryptedBlob(t *testing.T) {
	const hash = "0000000000000000000000000000000000000000000000000000000000000e04"
	blobs, store := serverEncryptedFixture(t, hash, []byte("encrypted video bytes"))
	video, err := NewVideoService(blobs, store, nil, VideoConfig{WorkDir: t.TempDir(), FFmpegPath: "/bin/true"}, zap.NewNop())
	require.NoError(t, err)

	_, err = video.StartTranscode(context.Background(), hash, nil)
	require.ErrorIs(t, err, core.ErrBlobServerEncrypted)
}
