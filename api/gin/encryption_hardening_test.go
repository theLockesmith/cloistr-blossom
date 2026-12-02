package gin

import (
	"bytes"
	"context"
	"errors"
	"image"
	pngenc "image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// recordingCache is a cache that remembers every key it was asked to store.
type recordingCache struct {
	cache.Cache
	mu   sync.Mutex
	sets []string
}

func (c *recordingCache) Get(context.Context, string) ([]byte, bool) { return nil, false }
func (c *recordingCache) Set(_ context.Context, key string, _ []byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sets = append(c.sets, key)
	return nil
}

type cachingServices struct {
	blobHeaderServices
	cache *recordingCache
}

func (s cachingServices) Cache() cache.Cache { return s.cache }

// Resized variants of a server-encrypted image were cached as plaintext in
// the shared cache (Dragonfly, which other services share), undoing
// encryption at rest for them.
func TestGetBlob_NoVariantCacheForServerEncrypted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rc := &recordingCache{}
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	var png bytes.Buffer
	require.NoError(t, pngenc.Encode(&png, img))
	svc := cachingServices{
		blobHeaderServices: blobHeaderServices{blobs: &oneBlobStorage{blob: core.Blob{
			Sha256: testBlobHash, Type: "image/png", Blob: png.Bytes(), Size: int64(png.Len()), EncryptionMode: core.EncryptionModeServer,
		}}},
		cache: rc,
	}
	r := gin.New()
	r.GET("/:hash", getBlob(svc))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+testBlobHash+"?width=4", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "MISS", w.Header().Get("X-Cache"), "the image was not resized, so the cache path never ran")
	assert.Empty(t, rc.sets, "cached a plaintext derivative of a server-encrypted blob")
}

// failingBatch streams a few archive bytes, then fails, as a blob deleted
// between the descriptor pass and the stream does.
type failingBatch struct{ core.BatchService }

func (failingBatch) Download(context.Context, *core.BatchDownloadRequest) (io.ReadCloser, *core.BatchDownloadResponse, error) {
	// More than the server's write buffer, so the 200 is on the wire first.
	return io.NopCloser(io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("p"), 64<<10)), errReader{})),
		&core.BatchDownloadResponse{Filename: "b.zip", ContentType: "application/zip", FileCount: 3}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("blob vanished mid-stream") }

// A copy error mid-stream used to end the chunked 200 normally, so a tar cut
// at an entry boundary looked complete. The response must be aborted, through
// the router's real recovery middleware, so the client sees a failed transfer.
func TestBatchDownload_MidStreamFailureAbortsTheResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(recoveryMiddleware(zap.NewNop()))
	r.POST("/batch/download", NewBatchController(failingBatch{}, nil, nil).BatchDownload)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/batch/download", "application/json", strings.NewReader(`{"hashes":["x"]}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err = io.ReadAll(resp.Body)
	require.Error(t, err, "a truncated archive arrived as a complete response")
}

// Batch JSON bodies were read whole, however large.
func TestBatchRequests_BodyIsCapped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	c := NewBatchController(failingBatch{}, nil, nil)
	r.POST("/batch/download", c.BatchDownload)
	r.POST("/batch/status", c.BatchStatus)

	big := `{"hashes":["` + strings.Repeat("a", 2<<20) + `"]}`
	for _, path := range []string{"/batch/download", "/batch/status"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(big)))
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, path)
	}
}

// The bandwidth limiter charged only GET responses, so POST /batch/download
// was limited by request count alone.
func TestBandwidth_BatchDownloadIsCharged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	conf := &config.RateLimitingConfig{Enabled: true}
	conf.Bandwidth.DownloadMBPerMinute = 1
	conf.Bandwidth.UploadMBPerMinute = 1

	var mu sync.Mutex
	charged := map[string]int64{}
	over := false
	limiter := &mockBandwidthLimiter{
		allowBytesFunc: func(_ context.Context, key string, n int64, limit int64, _ time.Duration) (bool, int64, time.Time) {
			mu.Lock()
			defer mu.Unlock()
			if strings.HasPrefix(key, "download:") && over {
				return false, 0, time.Now().Add(time.Minute)
			}
			charged[key] += n
			return true, limit - charged[key], time.Now().Add(time.Minute)
		},
	}
	r := gin.New()
	r.Use(BandwidthLimitMiddleware(limiter, conf, zap.NewNop()))
	ran := false
	r.POST("/batch/download", func(c *gin.Context) {
		ran = true
		c.Data(http.StatusOK, "application/zip", bytes.Repeat([]byte("z"), 1000))
	})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/batch/download", strings.NewReader(`{}`)))
	require.Equal(t, http.StatusOK, w.Code)
	var downloadBytes int64
	for k, v := range charged {
		if strings.HasPrefix(k, "download:") {
			downloadBytes += v
		}
	}
	assert.Equal(t, int64(1000), downloadBytes, "the archive bytes were not charged as a download")

	// Over the download budget: refused before the archive is built.
	over, ran = true, false
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/batch/download", strings.NewReader(`{}`)))
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.False(t, ran, "built an archive for an address over its download budget")
}

func TestBatchConcurrencyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	r := gin.New()
	r.POST("/batch/download", downloadConcurrencyLimit(1, 1), func(c *gin.Context) {
		entered <- struct{}{}
		<-release
		c.Status(http.StatusOK)
	})

	first := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/batch/download", nil))
		first <- w.Code
	}()
	<-entered

	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/batch/download", nil))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("a second batch request ran while the first held the only slot")
	}
	close(release)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, http.StatusOK, <-first)
}

func TestNewHTTPServer_HasTimeouts(t *testing.T) {
	s := NewHTTPServer(":0", http.NotFoundHandler())
	assert.NotZero(t, s.ReadHeaderTimeout)
	assert.NotZero(t, s.ReadTimeout)
	assert.NotZero(t, s.WriteTimeout)
	assert.NotZero(t, s.IdleTimeout)
}
