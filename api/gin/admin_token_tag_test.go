package gin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// countingStore counts the session lookups and logouts that reach the store.
type countingStore struct {
	core.AdminSessionStore
	gets, ends atomic.Int64
}

func (c *countingStore) Get(ctx context.Context, tokenHash string) (*core.AdminSession, error) {
	c.gets.Add(1)
	return c.AdminSessionStore.Get(ctx, tokenHash)
}

func (c *countingStore) End(ctx context.Context, tokenHash string) error {
	c.ends.Add(1)
	return c.AdminSessionStore.End(ctx, tokenHash)
}

func randomHex(t *testing.T, n int) string {
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

// A flood of tokens that were not made here never reaches the session store,
// so it cannot take the store's query slots from a real admin.
func TestAdminJunkTokensNeverReachTheStore(t *testing.T) {
	env := newAdminEnv(t)
	var store *countingStore
	r, _ := env.serverWith(func(s core.Services) core.Services {
		store = &countingStore{AdminSessionStore: s.AdminSessions()}
		return servicesWithSessions{s, store}
	})
	token := env.login(r)
	flip := map[byte]byte{'0': '1'}
	last := token[len(token)-1]
	other, ok := flip[last]
	if !ok {
		other = '0'
	}

	junk := []string{
		token[:len(token)-1] + string(other), // a real token with its tag changed
		token[:64],                           // a real token without its tag
		strings.ToUpper(token),               // same bytes, but not as issued
		"x",
	}
	for i := 0; i < 50; i++ {
		junk = append(junk, randomHex(t, 32), randomHex(t, 48))
	}
	for _, j := range junk {
		for _, with := range []func(*http.Request, string){withCookie, withBearer} {
			assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, j, with).Code)
			adminCall(r, http.MethodGet, "/admin/api/session", j, with)
			adminCall(r, http.MethodPost, "/admin/api/logout", j, with)
		}
	}
	assert.Zero(t, store.gets.Load(), "session lookups reached the store")
	assert.Zero(t, store.ends.Load(), "logouts reached the store")

	// The real token still works, and is looked up.
	assert.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, token, withCookie).Code)
	assert.Equal(t, int64(1), store.gets.Load())
}

func TestAdminTokenTag(t *testing.T) {
	key := make([]byte, 32)
	token, err := newAdminToken(key)
	require.NoError(t, err)
	assert.Len(t, token, 2*(adminTokenRandomLen+adminTokenTagLen))
	assert.True(t, adminTokenTagged(key, token))
	otherKey := append([]byte{1}, key[1:]...)
	assert.False(t, adminTokenTagged(otherKey, token), "a token from another key")
	assert.False(t, adminTokenTagged(key, token+"00"))
	assert.False(t, adminTokenTagged(key, ""))
}

// keylessStore cannot load the token key, but would accept any session.
type keylessStore struct {
	core.AdminSessionStore
	pubkey     string
	gets, ends atomic.Int64
}

func (k *keylessStore) TokenKey(context.Context) ([]byte, error) {
	return nil, errors.New("database unavailable")
}

func (k *keylessStore) Get(context.Context, string) (*core.AdminSession, error) {
	k.gets.Add(1)
	return &core.AdminSession{Pubkey: k.pubkey, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (k *keylessStore) End(context.Context, string) error {
	k.ends.Add(1)
	return nil
}

// Without the token key no token can be checked, so every request is refused
// as unavailable: the check is never skipped, even when the store would
// accept the session.
func TestAdminTokenCheckDoesNotFailOpenWithoutKey(t *testing.T) {
	env := newAdminEnv(t)
	var store *keylessStore
	r, _ := env.serverWith(func(s core.Services) core.Services {
		store = &keylessStore{AdminSessionStore: s.AdminSessions(), pubkey: env.pk}
		return servicesWithSessions{s, store}
	})
	for _, token := range []string{randomHex(t, 48), randomHex(t, 32), "x"} {
		for _, with := range []func(*http.Request, string){withCookie, withBearer} {
			assertNoSession(t, adminCall(r, http.MethodGet, adminPage, token, with), http.StatusServiceUnavailable, "page")
			assertNoSession(t, adminCall(r, http.MethodGet, "/admin/api/session", token, with), http.StatusServiceUnavailable, "session check")
			out := adminCall(r, http.MethodPost, "/admin/api/logout", token, with)
			assert.Equal(t, http.StatusServiceUnavailable, out.Code, "logout")
			assert.Empty(t, out.Header().Get("Set-Cookie"), "logout")
		}
	}
	assertNoSession(t, env.postLogin(r, env.loginEvent(time.Now(), time.Now().Add(5*time.Minute))), http.StatusServiceUnavailable, "login")
	assert.Zero(t, store.gets.Load(), "lookups made without a key")
	assert.Zero(t, store.ends.Load(), "logouts made without a key")
}
