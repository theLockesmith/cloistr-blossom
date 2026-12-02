package gin

import (
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// recoveryMiddleware recovers handler panics: it logs them and answers 500.
// It lets http.ErrAbortHandler through, so net/http drops the connection: a
// handler that has already sent part of a response uses that to tell the
// client the response failed, which a normal ending would hide. ginzap's
// recovery swallowed it and ended such responses normally. It also logs the
// path only, not the request headers, which carry nostr auth events.
func recoveryMiddleware(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			if r == http.ErrAbortHandler {
				// The panic skips ginzap's access line, which runs after
				// c.Next(), so this line carries the access fields.
				log.Warn("response aborted",
					zap.Int("status", c.Writer.Status()),
					zap.String("method", c.Request.Method),
					zap.String("path", c.Request.URL.Path),
					zap.String("ip", c.ClientIP()),
					zap.Int("size", c.Writer.Size()),
					zap.Duration("latency", time.Since(start)),
					zap.String("errors", c.Errors.String()))
				panic(r)
			}
			if isBrokenConnection(r) {
				log.Warn("client connection broken",
					zap.String("path", c.Request.URL.Path),
					zap.Any("error", r))
				c.Abort()
				return
			}
			log.Error("[Recovery from panic]",
				zap.Any("error", r),
				zap.String("method", c.Request.Method),
				zap.String("path", c.Request.URL.Path),
				zap.Stack("stack"))
			c.AbortWithStatus(http.StatusInternalServerError)
		}()
		c.Next()
	}
}

func isBrokenConnection(r any) bool {
	err, ok := r.(error)
	if !ok {
		return false
	}
	var se *os.SyscallError
	if !errors.As(err, new(*net.OpError)) || !errors.As(err, &se) {
		return false
	}
	msg := strings.ToLower(se.Error())
	return strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset by peer")
}

// maxConcurrentBatchDownloads caps batch downloads in flight per process,
// and maxBatchDownloadsPerIP caps them per client address. A batch download
// needs no auth, holds a blob in memory and streams for as long as the
// client reads, so without these a few slow readers could exhaust the server.
const (
	maxConcurrentBatchDownloads = 8
	maxBatchDownloadsPerIP      = 2
)

// downloadConcurrencyLimit lets at most total requests through at once, and
// at most perIP from one client address, answering 503 with Retry-After to
// the rest.
func downloadConcurrencyLimit(total, perIP int) gin.HandlerFunc {
	var mu sync.Mutex
	inFlight := 0
	byIP := make(map[string]int)
	return func(c *gin.Context) {
		ip := c.ClientIP()
		mu.Lock()
		if inFlight >= total || byIP[ip] >= perIP {
			mu.Unlock()
			c.Header("Retry-After", "5")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error":   "SERVICE_UNAVAILABLE",
				"message": "too many batch downloads in progress, try again shortly",
			})
			return
		}
		inFlight++
		byIP[ip]++
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			if byIP[ip]--; byIP[ip] == 0 {
				delete(byIP, ip)
			}
			mu.Unlock()
		}()
		c.Next()
	}
}
