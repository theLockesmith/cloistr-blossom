package gin

import (
	"net/http"
	"time"
)

// NewHTTPServer returns the API's HTTP server with timeouts, so a slow or
// stalled client cannot hold a connection forever. The read and write limits
// are long because uploads (100 MB) and batch archives (500 MB) can take
// minutes on a slow link; the WebSocket handler clears its deadlines after
// the upgrade, since a notification feed is meant to stay open.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Minute,
		WriteTimeout:      30 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}
