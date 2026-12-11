package gin

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

const adminTestServer = "files.test.invalid"

// adminEnv runs the production router (SetupRoutes) over the real services.
type adminEnv struct {
	t      *testing.T
	sk, pk string
	dbPath string
}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	sk := nostr.GeneratePrivateKey()
	pk, err := nostr.GetPublicKey(sk)
	require.NoError(t, err)
	return &adminEnv{t: t, sk: sk, pk: pk, dbPath: t.TempDir() + "/admin.sqlite3"}
}

// server starts one replica on the environment's database, built the way
// cmd/api builds it.
func (e *adminEnv) server() (*gin.Engine, *sql.DB) {
	return e.serverWith(func(s core.Services) core.Services { return s })
}

func (e *adminEnv) serverWith(wrap func(core.Services) core.Services) (*gin.Engine, *sql.DB) {
	e.t.Helper()
	database, err := db.NewDBWithConfig(db.DBConfig{Driver: "sqlite", DSN: e.dbPath}, "../../db/migrations")
	require.NoError(e.t, err)
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(func() { cancel(); database.Close() })

	conf := &config.Config{CdnUrl: "https://" + adminTestServer, AdminPubkey: e.pk}
	conf.Storage.Backend = "local"
	conf.Storage.Local.Path = e.t.TempDir()
	log := zap.NewNop()
	services := wrap(service.New(ctx, database, db.New(database), conf, nil, log))
	return SetupRoutes(services, conf.CdnUrl, e.pk, conf, nil, log), database
}

// loginEvent returns a signed login event. The nonce keeps events made in the
// same second distinct.
func (e *adminEnv) loginEvent(createdAt, expiration time.Time) nostr.Event {
	return e.loginEventFor(createdAt, expiration, adminTestServer)
}

func (e *adminEnv) loginEventFor(createdAt, expiration time.Time, servers ...string) nostr.Event {
	e.t.Helper()
	ev := nostr.Event{
		Kind:      24242,
		CreatedAt: nostr.Timestamp(createdAt.Unix()),
		Tags: nostr.Tags{
			{"t", "admin"},
			{"expiration", strconv.FormatInt(expiration.Unix(), 10)},
			{"nonce", nostr.GeneratePrivateKey()},
		},
	}
	for _, s := range servers {
		ev.Tags = append(ev.Tags, nostr.Tag{"server", s})
	}
	require.NoError(e.t, ev.Sign(e.sk))
	return ev
}

func (e *adminEnv) postLogin(r http.Handler, ev nostr.Event) *httptest.ResponseRecorder {
	e.t.Helper()
	raw, err := json.Marshal(ev)
	require.NoError(e.t, err)
	body, err := json.Marshal(AdminLoginRequest{AuthEvent: base64.StdEncoding.EncodeToString(raw)})
	require.NoError(e.t, err)
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func (e *adminEnv) login(r http.Handler) string {
	e.t.Helper()
	w := e.postLogin(r, e.loginEvent(time.Now(), time.Now().Add(5*time.Minute)))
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

func TestAdminLogoutOnAnotherReplica(t *testing.T) {
	for name, with := range map[string]func(*http.Request, string){"cookie": withCookie, "bearer": withBearer} {
		t.Run(name, func(t *testing.T) {
			env := newAdminEnv(t)
			a, _ := env.server()
			b, _ := env.server()
			token, other := env.login(a), env.login(a)
			for name, r := range map[string]http.Handler{"a": a, "b": b} {
				require.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, token, with).Code, "before logout, "+name)
			}

			require.Equal(t, http.StatusOK, adminCall(b, http.MethodPost, "/admin/api/logout", token, with).Code)

			restarted, _ := env.server()
			for name, r := range map[string]http.Handler{"a": a, "b": b, "restarted": restarted} {
				assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, token, with).Code, name)
				assert.Equal(t, http.StatusOK, adminCall(r, http.MethodGet, adminPage, other, with).Code, "another session, "+name)
			}
		})
	}
}

func TestAdminSessionEndsWhenTheAdminChanges(t *testing.T) {
	env := newAdminEnv(t)
	r, _ := env.server()
	token := env.login(r)
	env.pk = nostr.GeneratePrivateKey() // any other 64 hex digits
	r, _ = env.server()
	assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, token, withCookie).Code)
}

func TestAdminSessionTokenIsNotStored(t *testing.T) {
	env := newAdminEnv(t)
	r, database := env.server()
	token := env.login(r)
	var stored string
	require.NoError(t, database.QueryRow(`SELECT token_hash FROM admin_sessions`).Scan(&stored))
	assert.NotEqual(t, token, stored)
	assert.Equal(t, http.StatusUnauthorized, adminCall(r, http.MethodGet, adminPage, stored, withCookie).Code)
}

// frozenConnector is a database that never answers and ignores the context.
type frozenConnector struct{ released chan struct{} }

func (f frozenConnector) Connect(context.Context) (driver.Conn, error) {
	<-f.released
	return nil, driver.ErrBadConn
}
func (f frozenConnector) Driver() driver.Driver { return nil }

type servicesWithSessions struct {
	core.Services
	sessions core.AdminSessionStore
}

func (s servicesWithSessions) AdminSessions() core.AdminSessionStore { return s.sessions }

func TestAdminRefusedInTimeWhenDatabaseHangs(t *testing.T) {
	env := newAdminEnv(t)
	frozen := frozenConnector{make(chan struct{})}
	t.Cleanup(func() { close(frozen.released) })
	r, _ := env.serverWith(func(s core.Services) core.Services {
		return servicesWithSessions{s, service.NewAdminSessionStore(db.New(sql.OpenDB(frozen)), zap.NewNop())}
	})

	for name, call := range map[string]func() *httptest.ResponseRecorder{
		"page": func() *httptest.ResponseRecorder { return adminCall(r, http.MethodGet, adminPage, "x", withCookie) },
		"logout": func() *httptest.ResponseRecorder {
			return adminCall(r, http.MethodPost, "/admin/api/logout", "x", withCookie)
		},
		"login": func() *httptest.ResponseRecorder {
			return env.postLogin(r, env.loginEvent(time.Now(), time.Now().Add(5*time.Minute)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- call() }()
			select {
			case w := <-done:
				assertNoSession(t, w, http.StatusServiceUnavailable, name)
			case <-time.After(10 * time.Second):
				t.Fatal("no answer within 10s")
			}
		})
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

func assertNoSession(t *testing.T, w *httptest.ResponseRecorder, status int, msg string) {
	t.Helper()
	assert.Equal(t, status, w.Code, msg)
	assert.Empty(t, w.Header().Get("Set-Cookie"), msg)
	assert.NotContains(t, w.Body.String(), `"token"`, msg)
}

func TestAdminLoginEventWorksOnce(t *testing.T) {
	env := newAdminEnv(t)
	a, _ := env.server()
	b, _ := env.server()
	ev := env.loginEvent(time.Now(), time.Now().Add(24*time.Hour))
	first := env.postLogin(a, ev)
	require.Equal(t, http.StatusOK, first.Code)
	var session AdminLoginResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &session))
	require.Equal(t, http.StatusOK, adminCall(a, http.MethodPost, "/admin/api/logout", session.Token, withCookie).Code)

	// The signature does not cover the id field, so the sender can change it.
	renamed := ev
	renamed.ID = nostr.GeneratePrivateKey()
	restarted, _ := env.server()
	for name, r := range map[string]http.Handler{"same replica": a, "replica b": b, "restarted": restarted} {
		assertNoSession(t, env.postLogin(r, ev), http.StatusUnauthorized, name)
		assertNoSession(t, env.postLogin(r, renamed), http.StatusUnauthorized, "other id, "+name)
	}
	env.login(b) // a new event still works
}

func TestAdminLoginEventWorksOnceConcurrently(t *testing.T) {
	env := newAdminEnv(t)
	a, _ := env.server()
	b, _ := env.server()
	ev := env.loginEvent(time.Now(), time.Now().Add(5*time.Minute))

	const n = 16
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { codes[i] = env.postLogin([]http.Handler{a, b}[i%2], ev).Code })
	}
	wg.Wait()
	accepted := 0
	for _, code := range codes {
		if code == http.StatusOK {
			accepted++
		}
	}
	assert.Equal(t, 1, accepted, "statuses: %v", codes)
}

func TestAdminLoginEventAge(t *testing.T) {
	env := newAdminEnv(t)
	r, _ := env.server()
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		created, expires time.Duration // from now
		want             int
	}{
		"fresh, long expiration":     {0, day, http.StatusOK},
		"four minutes old":           {-4 * time.Minute, day, http.StatusOK},
		"just inside the tolerance":  {-5*time.Minute - 10*time.Second, day, http.StatusOK},
		"seven minutes old":          {-7 * time.Minute, day, http.StatusUnauthorized},
		"hours old":                  {-3 * time.Hour, day, http.StatusUnauthorized},
		"signer clock slightly fast": {10 * time.Second, day, http.StatusOK},
		"from the future":            {2 * time.Minute, day, http.StatusUnauthorized},
		"own expiration passed":      {-2 * time.Minute, -time.Minute, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			w := env.postLogin(r, env.loginEvent(now.Add(tc.created), now.Add(tc.expires)))
			if tc.want == http.StatusOK {
				assert.Equal(t, tc.want, w.Code, w.Body)
				return
			}
			assertNoSession(t, w, tc.want, name)
		})
	}
}

func TestAdminLoginRefusedWhenStoreCannotAnswer(t *testing.T) {
	env := newAdminEnv(t)
	r, database := env.server()
	require.NoError(t, database.Close())
	w := env.postLogin(r, env.loginEvent(time.Now(), time.Now().Add(5*time.Minute)))
	assertNoSession(t, w, http.StatusServiceUnavailable, "store down")
}

func TestAdminLoginEventMustNameThisServer(t *testing.T) {
	env := newAdminEnv(t)
	r, _ := env.server()
	for name, tc := range map[string]struct {
		servers []string
		want    int
	}{
		"this server":           {[]string{adminTestServer}, http.StatusOK},
		"upper case":            {[]string{"FILES.test.invalid"}, http.StatusOK},
		"no server":             {nil, http.StatusUnauthorized},
		"empty":                 {[]string{""}, http.StatusUnauthorized},
		"another server":        {[]string{"files.other.invalid"}, http.StatusUnauthorized},
		"parent domain":         {[]string{"test.invalid"}, http.StatusUnauthorized},
		"subdomain":             {[]string{"x." + adminTestServer}, http.StatusUnauthorized},
		"this and another":      {[]string{adminTestServer, "files.other.invalid"}, http.StatusUnauthorized},
		"another and then this": {[]string{"files.other.invalid", adminTestServer}, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			ev := env.loginEventFor(now, now.Add(5*time.Minute), tc.servers...)
			if tc.want == http.StatusOK {
				w := env.postLogin(r, ev)
				assert.Equal(t, tc.want, w.Code, w.Body)
				return
			}
			assertNoSession(t, env.postLogin(r, ev), tc.want, name)
			// The sender also controls the Host header.
			spoofed := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				req.Host = "files.other.invalid"
				req.Header.Set("X-Forwarded-Host", "files.other.invalid")
				r.ServeHTTP(w, req)
			})
			assertNoSession(t, env.postLogin(spoofed, ev), tc.want, name+", spoofed host")
		})
	}
}

// The login page names the configured server whatever host it is opened on.
func TestAdminLoginPageNamesTheServer(t *testing.T) {
	env := newAdminEnv(t)
	r, _ := env.server()
	req := httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	req.Host = "alias.test.invalid"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "const SERVER_NAME = '"+adminTestServer+"';")
	assert.Contains(t, w.Body.String(), "['server', SERVER_NAME]")
}

func TestAdminServerName(t *testing.T) {
	for in, want := range map[string]string{
		"https://files.cloistr.xyz":         "files.cloistr.xyz",
		"https://files.staging.cloistr.xyz": "files.staging.cloistr.xyz",
		"https://Files.Example:8443/path/":  "files.example",
		"files.example":                     "",
		"":                                  "",
	} {
		assert.Equal(t, want, adminServerName(in), in)
	}
}

func TestAdminLoginRefusedWithoutServerName(t *testing.T) {
	env := newAdminEnv(t)
	m := NewAdminAuthManager(env.pk, "", nil, zap.NewNop())
	now := time.Now()
	raw, err := json.Marshal(env.loginEventFor(now, now.Add(5*time.Minute), ""))
	require.NoError(t, err)
	_, err = m.VerifyNostrAdminAuth(base64.StdEncoding.EncodeToString(raw))
	assert.ErrorContains(t, err, "not for this server")
}
