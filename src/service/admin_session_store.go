package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// adminSessionStoreTimeout is how long an admin request waits for the database
// to answer about its session.
const adminSessionStoreTimeout = 3 * time.Second

// adminSessionMaxQueries bounds the session queries running at once in this
// process, counting the ones left behind after a timeout. A database that
// stops answering then holds at most this many goroutines and connections for
// admin sessions, however many requests arrive; the rest are refused at the
// timeout without starting a query.
const adminSessionMaxQueries = 8

type adminSessionStore struct {
	queries *db.Queries
	timeout time.Duration
	slots   chan struct{}
	log     *zap.Logger
}

// NewAdminSessionStore returns a core.AdminSessionStore on the database.
func NewAdminSessionStore(queries *db.Queries, log *zap.Logger) core.AdminSessionStore {
	return &adminSessionStore{
		queries: queries,
		timeout: adminSessionStoreTimeout,
		slots:   make(chan struct{}, adminSessionMaxQueries),
		log:     log,
	}
}

// within runs a query and stops waiting for it at the timeout. The context
// alone does not do that: lib/pq keeps reading from a server that stopped
// answering after the context is done. The query is then left behind and ends
// when its connection does. It holds one of slots until then, so left-behind
// queries cannot pile up: with every slot taken, within waits for one until
// the timeout and then gives up without querying.
func within[T any](ctx context.Context, slots chan struct{}, timeout time.Duration, query func(context.Context) (T, error)) (T, error) {
	type result struct {
		val T
		err error
	}
	var zero T
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-slots }()
		val, err := query(ctx)
		done <- result{val, err}
	}()
	select {
	case r := <-done:
		return r.val, r.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (s *adminSessionStore) Create(ctx context.Context, tokenHash, loginEvent string, session core.AdminSession) (bool, error) {
	// One insert decides, so of two concurrent logins with one event only one
	// succeeds.
	n, err := within(ctx, s.slots, s.timeout, func(ctx context.Context) (int64, error) {
		return s.queries.CreateAdminSession(ctx, db.CreateAdminSessionParams{
			TokenHash:  tokenHash,
			LoginEvent: loginEvent,
			Pubkey:     session.Pubkey,
			ExpiresAt:  session.ExpiresAt.Unix(),
		})
	})
	if err != nil {
		return false, fmt.Errorf("create admin session: %w", err)
	}
	// Only logins add rows, so clearing old ones here bounds the table. The
	// session exists already; a failed cleanup does not undo it.
	if _, err := within(ctx, s.slots, s.timeout, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.queries.DeleteExpiredAdminSessions(ctx, time.Now().Unix())
	}); err != nil {
		s.log.Warn("clean up expired admin sessions", zap.Error(err))
	}
	return n == 1, nil
}

func (s *adminSessionStore) Get(ctx context.Context, tokenHash string) (*core.AdminSession, error) {
	row, err := within(ctx, s.slots, s.timeout, func(ctx context.Context) (db.GetAdminSessionRow, error) {
		return s.queries.GetAdminSession(ctx, tokenHash)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up admin session: %w", err)
	}
	session := &core.AdminSession{Pubkey: row.Pubkey, ExpiresAt: time.Unix(row.ExpiresAt, 0)}
	if !time.Now().Before(session.ExpiresAt) {
		return nil, nil
	}
	return session, nil
}

func (s *adminSessionStore) End(ctx context.Context, tokenHash string) error {
	if _, err := within(ctx, s.slots, s.timeout, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.queries.EndAdminSession(ctx, db.EndAdminSessionParams{
			TokenHash:   tokenHash,
			LoggedOutAt: sql.NullInt64{Int64: time.Now().Unix(), Valid: true},
		})
	}); err != nil {
		return fmt.Errorf("end admin session: %w", err)
	}
	return nil
}

func (s *adminSessionStore) TokenKey(ctx context.Context) ([]byte, error) {
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("make admin token key: %w", err)
	}
	// Of replicas starting together, the first insert wins and all read it.
	stored, err := within(ctx, s.slots, s.timeout, func(ctx context.Context) (string, error) {
		if err := s.queries.InsertAdminTokenKey(ctx, hex.EncodeToString(fresh)); err != nil {
			return "", err
		}
		return s.queries.GetAdminTokenKey(ctx)
	})
	if err != nil {
		return nil, fmt.Errorf("read admin token key: %w", err)
	}
	key, err := hex.DecodeString(stored)
	if err != nil || len(key) != 32 {
		return nil, errors.New("admin token key in the database is malformed")
	}
	return key, nil
}
