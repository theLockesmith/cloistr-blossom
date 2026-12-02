package gin

import (
	"errors"
	"net"
	"net/http"
	"os"
	"strings"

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
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			if r == http.ErrAbortHandler {
				log.Warn("response aborted",
					zap.String("method", c.Request.Method),
					zap.String("path", c.Request.URL.Path),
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

// maxConcurrentBatchRequests caps batch requests in flight per process. A
// batch download holds a blob in memory and streams for as long as the
// client reads, so an unbounded number of them is an easy way to exhaust the
// server.
const maxConcurrentBatchRequests = 8

// batchConcurrencyLimit lets at most n requests through at once and answers
// 503 with Retry-After to the rest.
func batchConcurrencyLimit(n int) gin.HandlerFunc {
	slots := make(chan struct{}, n)
	return func(c *gin.Context) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			c.Next()
		default:
			c.Header("Retry-After", "5")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error":   "SERVICE_UNAVAILABLE",
				"message": "too many batch requests in progress, try again shortly",
			})
		}
	}
}
