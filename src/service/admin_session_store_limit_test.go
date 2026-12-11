package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
)

// hungDatabase never answers and ignores the context, as lib/pq does when the
// server stops responding. It counts the queries that reached it.
type hungDatabase struct {
	reached  atomic.Int64
	released chan struct{}
}

func (h *hungDatabase) Connect(context.Context) (driver.Conn, error) {
	h.reached.Add(1)
	<-h.released
	return nil, driver.ErrBadConn
}
func (h *hungDatabase) Driver() driver.Driver { return nil }

// While the database hangs, left-behind session queries stay bounded however
// many requests arrive, every request still gets its answer in time, and the
// queries come back once the database answers again.
func TestAdminSessionQueriesAreBoundedWhenDatabaseHangs(t *testing.T) {
	hung := &hungDatabase{released: make(chan struct{})}
	database := sql.OpenDB(hung)
	t.Cleanup(func() { database.Close() })
	store := NewAdminSessionStore(db.New(database), zap.NewNop()).(*adminSessionStore)
	store.timeout = 100 * time.Millisecond

	const requests = 10 * adminSessionMaxQueries
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.Get(context.Background(), "token")
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		}()
	}
	wg.Wait()
	assert.Less(t, time.Since(start), 2*time.Second, "requests waited past their timeout")
	assert.LessOrEqual(t, hung.reached.Load(), int64(adminSessionMaxQueries),
		"queries left running against the hung database")

	// Still hung, and every slot is held: a new request is refused in time
	// without adding a query.
	before := hung.reached.Load()
	_, err := store.Get(context.Background(), "token")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, before, hung.reached.Load())

	// Once the left-behind queries end, their slots are free again.
	close(hung.released)
	require.Eventually(t, func() bool {
		_, err := store.Get(context.Background(), "token")
		return !errors.Is(err, context.DeadlineExceeded) && hung.reached.Load() > before
	}, 5*time.Second, 50*time.Millisecond, "queries did not reach the database again")
}
