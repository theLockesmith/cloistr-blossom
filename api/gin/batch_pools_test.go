package gin

import (
	"bytes"
	"context"
	"fmt"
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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
)

// blockingBatch holds every download until release is closed.
type blockingBatch struct {
	core.BatchService
	release chan struct{}
	entered chan string
}

func (b *blockingBatch) Download(ctx context.Context, req *core.BatchDownloadRequest) (io.ReadCloser, *core.BatchDownloadResponse, error) {
	b.entered <- req.Hashes[0]
	<-b.release
	return io.NopCloser(strings.NewReader("zip")), &core.BatchDownloadResponse{Filename: "b.zip", ContentType: "application/zip"}, nil
}

func (b *blockingBatch) Status(context.Context, *core.BatchStatusRequest) (*core.BatchStatusResponse, error) {
	return &core.BatchStatusResponse{}, nil
}

func batchRouter(t *testing.T) (*gin.Engine, *blockingBatch) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	b := &blockingBatch{release: make(chan struct{}), entered: make(chan string, 64)}
	t.Cleanup(func() { close(b.release) })
	r := gin.New()
	RegisterBatchRoutes(r, NewBatchController(b, nil, nil), zap.NewNop())
	return r, b
}

func serve(r *gin.Engine, method, path, ip, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = ip + ":40000"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// holdDownload starts a download from ip that stays in flight, and waits
// until it holds its slot.
func holdDownload(t *testing.T, r *gin.Engine, b *blockingBatch, ip string, n int) {
	t.Helper()
	go serve(r, http.MethodPost, "/batch/download", ip, fmt.Sprintf(`{"hashes":["%064x"]}`, n))
	select {
	case <-b.entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("download %d from %s never started", n, ip)
	}
}

// Downloads (no auth) shared the /batch group's 8 slots with authenticated
// uploads, so 8 slow readers locked uploads out for up to the write timeout.
func TestBatchPools_DownloadsCannotStarveUploads(t *testing.T) {
	r, b := batchRouter(t)
	for i := 0; i < maxConcurrentBatchDownloads; i++ {
		holdDownload(t, r, b, fmt.Sprintf("192.0.2.%d", i+1), i)
	}

	for _, req := range []struct{ method, path, body string }{
		{http.MethodPost, "/batch/upload", ""},
		{http.MethodDelete, "/batch", `{"hashes":["x"]}`},
		{http.MethodPost, "/batch/status", `{"hashes":["x"]}`},
	} {
		w := serve(r, req.method, req.path, "198.51.100.1", req.body)
		assert.NotEqual(t, http.StatusServiceUnavailable, w.Code, "%s %s refused because downloads hold the slots", req.method, req.path)
	}
	// The download pool itself is full.
	w := serve(r, http.MethodPost, "/batch/download", "198.51.100.2", `{"hashes":["y"]}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// One address could take every download slot.
func TestBatchPools_PerAddressDownloadCap(t *testing.T) {
	r, b := batchRouter(t)
	for i := 0; i < maxBatchDownloadsPerIP; i++ {
		holdDownload(t, r, b, "203.0.113.7", i)
	}
	got := make(chan int, 1)
	go func() { got <- serve(r, http.MethodPost, "/batch/download", "203.0.113.7", `{"hashes":["z"]}`).Code }()
	select {
	case code := <-got:
		assert.Equal(t, http.StatusServiceUnavailable, code)
	case <-b.entered:
		t.Fatal("one address held more than its share of download slots")
	case <-time.After(2 * time.Second):
		t.Fatal("third download from one address neither refused nor started")
	}

	holdDownload(t, r, b, "203.0.113.8", 99) // another address still gets in
}

// Bytes were charged after c.Next(), which an aborted stream's panic skips,
// so an aborted batch download was never charged.
func TestBandwidth_AbortedBatchDownloadIsCharged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	conf := &config.RateLimitingConfig{Enabled: true}
	conf.Bandwidth.DownloadMBPerMinute = 1
	conf.Bandwidth.UploadMBPerMinute = 1
	var mu sync.Mutex
	var downloadBytes int64
	limiter := &mockBandwidthLimiter{
		allowBytesFunc: func(_ context.Context, key string, n int64, limit int64, _ time.Duration) (bool, int64, time.Time) {
			mu.Lock()
			defer mu.Unlock()
			if strings.HasPrefix(key, "download:") {
				downloadBytes += n
			}
			return true, limit, time.Now().Add(time.Minute)
		},
	}
	r := gin.New()
	r.Use(recoveryMiddleware(zap.NewNop()))
	r.Use(BandwidthLimitMiddleware(limiter, conf, zap.NewNop()))
	r.POST("/batch/download", func(c *gin.Context) {
		c.Status(http.StatusOK)
		_, _ = c.Writer.Write(bytes.Repeat([]byte("z"), 64<<10))
		c.Writer.Flush()
		panic(http.ErrAbortHandler)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/batch/download", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return downloadBytes == 64<<10
	}, 2*time.Second, 10*time.Millisecond, "the aborted stream's bytes were not charged")
}

// An aborted request skips ginzap's access line, which runs after c.Next();
// the abort log must carry the access fields instead.
func TestRecovery_AbortedRequestIsLoggedWithAccessFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zapcore.InfoLevel)
	r := gin.New()
	r.Use(recoveryMiddleware(zap.New(core)))
	r.POST("/batch/download", func(c *gin.Context) {
		c.Status(http.StatusOK)
		_, _ = c.Writer.Write(bytes.Repeat([]byte("z"), 64<<10))
		panic(http.ErrAbortHandler)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	resp, err := http.Post(srv.URL+"/batch/download", "application/json", strings.NewReader(`{}`))
	if err == nil {
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	require.Eventually(t, func() bool { return logs.FilterMessage("response aborted").Len() == 1 }, 2*time.Second, 10*time.Millisecond)
	fields := logs.FilterMessage("response aborted").All()[0].ContextMap()
	for _, k := range []string{"status", "size", "ip", "latency", "path", "method"} {
		assert.Contains(t, fields, k)
	}
	assert.EqualValues(t, http.StatusOK, fields["status"])
}

// slotBatch finishes each download at once, except the hash "abort", whose
// archive fails mid-stream.
type slotBatch struct{ core.BatchService }

func (slotBatch) Download(_ context.Context, req *core.BatchDownloadRequest) (io.ReadCloser, *core.BatchDownloadResponse, error) {
	body := io.Reader(strings.NewReader("zip"))
	if req.Hashes[0] == "abort" {
		body = io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("p"), 64<<10)), errReader{})
	}
	return io.NopCloser(body), &core.BatchDownloadResponse{Filename: "b.zip", ContentType: "application/zip"}, nil
}

// Slots must come back when a download ends, aborted or not; otherwise the
// pool fills up for good after a handful of requests. More sequential
// requests than either cap, from one address and from many, must all get in.
func TestBatchPools_SlotsComeBackAfterEachDownload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(recoveryMiddleware(zap.NewNop()))
	RegisterBatchRoutes(r, NewBatchController(slotBatch{}, nil, nil), zap.NewNop())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	download := func(ip, hash string) (int, error) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/batch/download", strings.NewReader(`{"hashes":["`+hash+`"]}`))
		require.NoError(t, err)
		req.Header.Set("X-Forwarded-For", ip)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		return resp.StatusCode, err
	}

	n := maxConcurrentBatchDownloads + 2
	for _, tc := range []struct {
		name string
		ip   func(i int) string
	}{
		{"one address", func(int) string { return "203.0.113.50" }},
		{"many addresses", func(i int) string { return fmt.Sprintf("198.51.100.%d", 10+i) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < n; i++ {
				hash := "ok"
				if i%3 == 1 {
					hash = "abort"
				}
				code, err := download(tc.ip(i), hash)
				require.NotEqual(t, http.StatusServiceUnavailable, code, "request %d refused: a slot was never given back", i)
				if hash == "abort" {
					require.Error(t, err, "request %d was meant to abort mid-stream", i)
				} else {
					require.NoError(t, err)
					require.Equal(t, http.StatusOK, code)
				}
			}
		})
	}
}
