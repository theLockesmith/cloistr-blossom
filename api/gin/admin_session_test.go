package gin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

// adminEnv runs the production router (SetupRoutes) over the real services.
type adminEnv struct {
	t      *testing.T
	sk, pk string
	dbPath string
}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// Every server in one test signs with the same key, so a refusal comes
	// from the session's state and not from a key that differs per process.
	prev := newAdminSigningKey
	newAdminSigningKey = func() ([]byte, error) { return bytes.Repeat([]byte{7}, 32), nil }
	t.Cleanup(func() { newAdminSigningKey = prev })

	sk := nostr.GeneratePrivateKey()
	pk, err := nostr.GetPublicKey(sk)
	require.NoError(t, err)
	return &adminEnv{t: t, sk: sk, pk: pk, dbPath: t.TempDir() + "/admin.sqlite3"}
}

// server starts one replica on the environment's database.
func (e *adminEnv) server() (*gin.Engine, *sql.DB) {
	e.t.Helper()
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: e.dbPath}, "../../db/migrations")
	require.NoError(e.t, err)
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(func() { cancel(); database.Close() })

	conf := &config.Config{CdnUrl: "http://test.invalid", AdminPubkey: e.pk}
	conf.Storage.Backend = "local"
	conf.Storage.Local.Path = e.t.TempDir()
	log := zap.NewNop()
	services := service.New(ctx, database, db.New(database), conf, nil, log)
	return SetupRoutes(services, conf.CdnUrl, e.pk, conf, nil, log), database
}

func (e *adminEnv) login(r http.Handler) string {
	e.t.Helper()
	ev := nostr.Event{
		Kind:      24242,
		CreatedAt: nostr.Now(),
		Tags: nostr.Tags{
			{"t", "admin"},
			{"expiration", strconv.FormatInt(time.Now().Add(5*time.Minute).Unix(), 10)},
		},
	}
	require.NoError(e.t, ev.Sign(e.sk))
	raw, err := json.Marshal(ev)
	require.NoError(e.t, err)
	body, err := json.Marshal(AdminLoginRequest{AuthEvent: base64.StdEncoding.EncodeToString(raw)})
	require.NoError(e.t, err)
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(e.t, http.StatusOK, w.Code, "login: %s", w.Body)
	var resp AdminLoginResponse
	require.NoError(e.t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp.Token
}

func withCookie(req *http.Request, token string) {
	req.AddCookie(&http.Cookie{Name: "admin_session", Value: token})
}

func withBearer(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
}

func adminCall(r http.Handler, method, path, token string, with func(*http.Request, string)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	with(req, token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// adminPage is an authenticated page that reads nothing from the database
// itself, so its status is the session check's answer alone.
const adminPage = "/admin/analytics"

func TestAdminLogoutEndsSession(t *testing.T) {
	for name, with := range map[string]func(*http.Request, string){"cookie": withCookie, "bearer": withBearer} {
		t.Run(name, func(t *testing.T) {
			env := newAdminEnv(t)
			r, _ := env.server()
			// Back to back, so both sessions usually expire in the same second.
			token, other := env.login(r), env.login(r)
			assert.NotEqual(t, token, other, "two logins share one session")
			require.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, token, with).Code)

			require.Equal(t, http.StatusOK, adminCall(r, http.MethodPost, "/admin/api/logout", token, with).Code)

			assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, token, with).Code, "page")
			assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, "/admin/api/stats", token, with).Code, "api")
			assert.JSONEq(t, `{"authenticated":false}`, adminCall(r, http.MethodGet, "/admin/api/session", token, with).Body.String())
			assert.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, other, with).Code, "another session")
			// Logging out twice is not an error.
			assert.Equal(t, http.StatusOK, adminCall(r, http.MethodPost, "/admin/api/logout", token, with).Code)
		})
	}
}

// Base64 decoding skips line breaks, so one session has many spellings.
func TestAdminLogoutCoversEverySpellingOfTheToken(t *testing.T) {
	env := newAdminEnv(t)
	r, _ := env.server()
	token := env.login(r)
	respelled := token[:8] + "\n" + token[8:]
	require.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, respelled, withBearer).Code, "accepted before logout")
	require.Equal(t, http.StatusOK, adminCall(r, http.MethodPost, "/admin/api/logout", token, withBearer).Code)
	assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, respelled, withBearer).Code)
}

func TestAdminLogoutHoldsOnOtherReplicasAndAfterRestart(t *testing.T) {
	env := newAdminEnv(t)
	a, _ := env.server()
	b, _ := env.server()
	token, other := env.login(a), env.login(a)
	require.Equal(t, http.StatusOK, adminCall(b, http.MethodGet, adminPage, token, withCookie).Code, "replica b before logout")

	require.Equal(t, http.StatusOK, adminCall(a, http.MethodPost, "/admin/api/logout", token, withCookie).Code)

	restarted, _ := env.server()
	for name, r := range map[string]http.Handler{"replica b": b, "restarted": restarted} {
		assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, token, withCookie).Code, name)
		assert.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, other, withCookie).Code, "another session, "+name)
	}
}

func TestAdminRefusedWhenSessionStoreCannotAnswer(t *testing.T) {
	env := newAdminEnv(t)
	r, database := env.server()
	token := env.login(r)
	require.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, token, withCookie).Code)
	require.NoError(t, database.Close())

	assert.Equal(t, http.StatusServiceUnavailable, adminCall(r, http.MethodGet, adminPage, token, withCookie).Code)
	assert.Equal(t, http.StatusServiceUnavailable, adminCall(r, http.MethodGet, "/admin/api/session", token, withCookie).Code)

	// A logout that was not recorded must not look like one that was.
	out := adminCall(r, http.MethodPost, "/admin/api/logout", token, withCookie)
	assert.Equal(t, http.StatusServiceUnavailable, out.Code)
	assert.Empty(t, out.Header().Get("Set-Cookie"), "cookie kept so the logout can be retried")
}
