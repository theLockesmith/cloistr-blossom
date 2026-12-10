package gin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	clerrors "git.aegis-hq.xyz/coldforge/cloistr-common/errors"
	"github.com/gin-gonic/gin"
	goNostr "github.com/nbd-wtf/go-nostr"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

const adminSessionTTL = 24 * time.Hour

// maxAdminLoginAge limits how long after signing a login event is accepted,
// whatever its expiration tag says. clockSkewTolerance is allowed on top.
const maxAdminLoginAge = 5 * time.Minute

// errSessionStoreUnavailable means the session's state could not be read or
// written. Access is refused, as it is for an invalid session.
var errSessionStoreUnavailable = errors.New("admin session store unavailable")

// AdminAuthManager handles admin authentication and session management. All
// session state is in the store, so every replica gives the same answer.
type AdminAuthManager struct {
	adminPubkey string
	serverName  string // what a login event's server tag must say
	store       core.AdminSessionStore
	log         *zap.Logger
}

// adminServerName returns the domain login events must name in their server tag
// (BUD-11): the host of the configured public URL. It never comes from the
// request, whose Host header the sender chooses. It is "" if the URL has no
// host, and then no login is accepted.
func adminServerName(publicURL string) string {
	u, err := url.Parse(publicURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// NewAdminAuthManager creates a new admin auth manager for the server at
// publicURL.
func NewAdminAuthManager(adminPubkey, publicURL string, store core.AdminSessionStore, log *zap.Logger) *AdminAuthManager {
	serverName := adminServerName(publicURL)
	if serverName == "" {
		log.Error("admin login disabled: cdn_url has no host", zap.String("cdn_url", publicURL))
	}

	return &AdminAuthManager{
		adminPubkey: adminPubkey,
		serverName:  serverName,
		store:       store,
		log:         log,
	}
}

// hashAdminToken returns the form of a session token that is stored. Tokens are
// 256 random bits, so a plain hash cannot be reversed by guessing.
func hashAdminToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateSession opens a session with a verified login event and returns its
// token. Each event opens one session: after that it is refused on every
// replica, also once the session has ended.
func (m *AdminAuthManager) CreateSession(ctx context.Context, login *goNostr.Event) (string, *core.AdminSession, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("generate session token: %w", err)
	}
	token := hex.EncodeToString(raw)
	session := &core.AdminSession{Pubkey: login.PubKey, ExpiresAt: time.Now().Add(adminSessionTTL)}
	// GetID computes the id from the signed content. The event's own id field
	// is not signed; the sender can write anything there.
	created, err := m.store.Create(ctx, hashAdminToken(token), login.GetID(), *session)
	if err != nil {
		m.log.Error("admin login refused: session not recorded", zap.Error(err))
		return "", nil, errSessionStoreUnavailable
	}
	if !created {
		return "", nil, errors.New("auth event was already used, sign a new one")
	}
	return token, session, nil
}

// ValidateSession returns the token's session if it is live. If the store
// cannot answer, the session is refused with errSessionStoreUnavailable.
func (m *AdminAuthManager) ValidateSession(ctx context.Context, token string) (*core.AdminSession, error) {
	session, err := m.store.Get(ctx, hashAdminToken(token))
	if err != nil {
		m.log.Error("admin access refused: session state unknown", zap.Error(err))
		return nil, errSessionStoreUnavailable
	}
	if session == nil {
		return nil, errors.New("no such session, or it has ended")
	}
	// Sessions outlive a restart, and the configured admin may have changed.
	if session.Pubkey != m.adminPubkey {
		return nil, errors.New("not an admin")
	}
	return session, nil
}

// InvalidateSession logs a session out on every replica.
func (m *AdminAuthManager) InvalidateSession(ctx context.Context, token string) error {
	if err := m.store.End(ctx, hashAdminToken(token)); err != nil {
		m.log.Error("admin logout not recorded", zap.Error(err))
		return errSessionStoreUnavailable
	}
	return nil
}

// VerifyNostrAdminAuth verifies a signed login event. CreateSession then makes
// sure it is used only once.
func (m *AdminAuthManager) VerifyNostrAdminAuth(eventBase64 string) (*goNostr.Event, error) {
	eventBytes, err := base64.StdEncoding.DecodeString(eventBase64)
	if err != nil {
		return nil, fmt.Errorf("invalid base64: %w", err)
	}

	ev := &goNostr.Event{}
	if err := json.Unmarshal(eventBytes, ev); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	// Verify signature
	if ok, err := ev.CheckSignature(); !ok || err != nil {
		return nil, fmt.Errorf("invalid signature")
	}

	// Must be kind 24242
	if ev.Kind != 24242 {
		return nil, fmt.Errorf("invalid event kind: expected 24242, got %d", ev.Kind)
	}

	// Check created_at is recent
	now := time.Now()
	if ev.CreatedAt.Time().After(now.Add(clockSkewTolerance)) {
		return nil, fmt.Errorf("event created_at is in the future")
	}
	if now.After(ev.CreatedAt.Time().Add(maxAdminLoginAge + clockSkewTolerance)) {
		return nil, fmt.Errorf("auth event is too old, sign a new one")
	}

	// Find required tags
	var tTag, expirationTag string
	var serverTags []string
	for _, tag := range ev.Tags {
		if len(tag) >= 2 {
			switch tag[0] {
			case "t":
				tTag = tag[1]
			case "expiration":
				expirationTag = tag[1]
			case "server":
				serverTags = append(serverTags, tag[1])
			}
		}
	}

	// Verify t tag is "admin"
	if tTag != "admin" {
		return nil, fmt.Errorf("invalid action: expected 'admin', got '%s'", tTag)
	}

	// Must name this server and no other, so that no other server can use it here
	if m.serverName == "" || len(serverTags) != 1 || !strings.EqualFold(serverTags[0], m.serverName) {
		return nil, fmt.Errorf("auth event is not for this server: expected one server tag, '%s'", m.serverName)
	}

	// Verify expiration
	if expirationTag == "" {
		return nil, fmt.Errorf("missing expiration tag")
	}

	var expiry int64
	fmt.Sscanf(expirationTag, "%d", &expiry)
	if time.Now().Unix() > expiry {
		return nil, fmt.Errorf("auth event expired")
	}

	// Verify pubkey is admin
	if ev.PubKey != m.adminPubkey {
		return nil, fmt.Errorf("not authorized: pubkey is not admin")
	}

	return ev, nil
}

// adminSessionToken returns the request's session token, from the cookie or
// else the Authorization header, or "" if it has none.
func adminSessionToken(c *gin.Context) string {
	if cookie, err := c.Cookie("admin_session"); err == nil && cookie != "" {
		return cookie
	}
	if token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer "); ok {
		return token
	}
	return ""
}

func abortSessionStoreUnavailable(c *gin.Context, message string) {
	clerrors.ServiceUnavailable(clerrors.CodeServiceUnavailable, message, 5).Abort(c)
}

// AdminSessionMiddleware protects routes with session token authentication.
func AdminSessionMiddleware(authManager *AdminAuthManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := adminSessionToken(c)
		if token == "" {
			clerrors.Unauthorized(clerrors.CodeAuthRequired, "authentication required").Abort(c)
			return
		}

		session, err := authManager.ValidateSession(c.Request.Context(), token)
		if errors.Is(err, errSessionStoreUnavailable) {
			abortSessionStoreUnavailable(c, "cannot check the session, try again")
			return
		}
		if err != nil {
			authManager.log.Debug("admin session validation failed", zap.Error(err))
			clerrors.Unauthorized(clerrors.CodeAuthInvalid, "invalid or expired session").Abort(c)
			return
		}

		c.Set("admin_session", session)
		c.Set("admin_pubkey", session.Pubkey)
		c.Next()
	}
}

// AdminLoginRequest is the request body for admin login.
type AdminLoginRequest struct {
	AuthEvent string `json:"auth_event"` // Base64-encoded signed Nostr event
}

// AdminLoginResponse is the response for successful admin login.
type AdminLoginResponse struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
	Pubkey    string `json:"pubkey"`
}

// adminLogin handles admin login via Nostr auth.
func adminLogin(authManager *AdminAuthManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req AdminLoginRequest
		if err := c.BindJSON(&req); err != nil {
			clerrors.BadRequest(clerrors.CodeInvalidInput, "invalid request body").Abort(c)
			return
		}

		if req.AuthEvent == "" {
			clerrors.BadRequest(clerrors.CodeInvalidInput, "auth_event is required").Abort(c)
			return
		}

		login, err := authManager.VerifyNostrAdminAuth(req.AuthEvent)
		var token string
		var session *core.AdminSession
		if err == nil {
			token, session, err = authManager.CreateSession(c.Request.Context(), login)
		}
		if errors.Is(err, errSessionStoreUnavailable) {
			abortSessionStoreUnavailable(c, "cannot log in right now, try again")
			return
		}
		if err != nil {
			authManager.log.Debug("admin login failed", zap.Error(err))
			clerrors.Unauthorized(clerrors.CodeAuthInvalid, err.Error()).Abort(c)
			return
		}

		// Set cookie for browser-based access
		// SECURITY: SameSite=Strict prevents CSRF attacks
		c.SetSameSite(http.SameSiteStrictMode)
		c.SetCookie(
			"admin_session",
			token,
			86400, // 24 hours
			"/admin",
			"",   // domain
			true, // secure (HTTPS only)
			true, // httpOnly
		)

		c.JSON(http.StatusOK, AdminLoginResponse{
			Token:     token,
			ExpiresAt: session.ExpiresAt.Unix(),
			Pubkey:    session.Pubkey,
		})
	}
}

// adminLogout handles admin logout.
func adminLogout(authManager *AdminAuthManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		if token := adminSessionToken(c); token != "" {
			if err := authManager.InvalidateSession(c.Request.Context(), token); err != nil {
				// Keep the cookie: the session is still live, and a retry needs it.
				abortSessionStoreUnavailable(c, "logout failed, the session is still active, try again")
				return
			}
		}

		// Clear cookie
		c.SetSameSite(http.SameSiteStrictMode)
		c.SetCookie(
			"admin_session",
			"",
			-1, // Delete cookie
			"/admin",
			"",
			true,
			true,
		)

		c.JSON(http.StatusOK, gin.H{"message": "logged out"})
	}
}

// adminCheckSession checks if the current session is valid.
func adminCheckSession(authManager *AdminAuthManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := adminSessionToken(c)
		if token == "" {
			c.JSON(http.StatusOK, gin.H{"authenticated": false})
			return
		}

		session, err := authManager.ValidateSession(c.Request.Context(), token)
		if errors.Is(err, errSessionStoreUnavailable) {
			abortSessionStoreUnavailable(c, "cannot check the session, try again")
			return
		}
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"authenticated": false})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"authenticated": true,
			"pubkey":        session.Pubkey,
			"expires_at":    session.ExpiresAt.Unix(),
		})
	}
}

// adminLoginPageHTML returns the admin login page HTML with NIP-07 and NIP-46 support.
// serverName goes into the event the page asks the admin to sign.
func adminLoginPageHTML(adminPubkey, serverName string) string {
	return `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>Blossom Admin Login</title>
    <script src="https://unpkg.com/@noble/hashes@1.3.3/sha256.js"></script>
    <script src="https://unpkg.com/@noble/secp256k1@2.0.0/index.js"></script>
    <style>
        * { box-sizing: border-box; margin: 0; padding: 0; }
        body {
            font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
            background: linear-gradient(135deg, #667eea 0%, #764ba2 100%);
            min-height: 100vh;
            display: flex;
            align-items: center;
            justify-content: center;
        }
        .login-container {
            background: white;
            padding: 40px;
            border-radius: 12px;
            box-shadow: 0 20px 60px rgba(0,0,0,0.3);
            width: 100%;
            max-width: 480px;
            text-align: center;
        }
        h1 {
            font-size: 24px;
            margin-bottom: 8px;
            color: #333;
        }
        .subtitle {
            color: #666;
            margin-bottom: 30px;
            font-size: 14px;
        }
        .btn {
            display: block;
            width: 100%;
            padding: 14px 20px;
            border: none;
            border-radius: 8px;
            cursor: pointer;
            font-size: 16px;
            font-weight: 500;
            transition: all 0.2s;
            margin-bottom: 12px;
        }
        .btn-primary {
            background: #6366f1;
            color: white;
        }
        .btn-primary:hover { background: #5558e3; }
        .btn-primary:disabled {
            background: #a5a6f6;
            cursor: not-allowed;
        }
        .btn-secondary {
            background: #f3f4f6;
            color: #374151;
        }
        .btn-secondary:hover { background: #e5e7eb; }
        .btn-bunker {
            background: #8b5cf6;
            color: white;
        }
        .btn-bunker:hover { background: #7c3aed; }
        .status {
            margin-top: 20px;
            padding: 12px;
            border-radius: 8px;
            font-size: 14px;
        }
        .status.error {
            background: #fef2f2;
            color: #dc2626;
            border: 1px solid #fecaca;
        }
        .status.success {
            background: #f0fdf4;
            color: #16a34a;
            border: 1px solid #bbf7d0;
        }
        .status.info {
            background: #eff6ff;
            color: #2563eb;
            border: 1px solid #bfdbfe;
        }
        .hidden { display: none; }
        .admin-pubkey {
            font-family: monospace;
            font-size: 11px;
            color: #9ca3af;
            word-break: break-all;
            margin-top: 20px;
            padding: 10px;
            background: #f9fafb;
            border-radius: 6px;
        }
        .divider {
            margin: 20px 0;
            border-top: 1px solid #e5e7eb;
            position: relative;
        }
        .divider span {
            position: absolute;
            top: -10px;
            left: 50%;
            transform: translateX(-50%);
            background: white;
            padding: 0 10px;
            color: #9ca3af;
            font-size: 12px;
        }
        .input-group {
            margin-top: 15px;
            text-align: left;
        }
        .input-group label {
            display: block;
            font-size: 13px;
            color: #374151;
            margin-bottom: 6px;
            font-weight: 500;
        }
        .input-group input {
            width: 100%;
            padding: 12px;
            border: 1px solid #d1d5db;
            border-radius: 8px;
            font-size: 14px;
            font-family: monospace;
        }
        .input-group input:focus {
            outline: none;
            border-color: #6366f1;
            box-shadow: 0 0 0 3px rgba(99, 102, 241, 0.1);
        }
        .input-group .hint {
            font-size: 11px;
            color: #9ca3af;
            margin-top: 4px;
        }
        .tabs {
            display: flex;
            margin-bottom: 20px;
            border-radius: 8px;
            background: #f3f4f6;
            padding: 4px;
        }
        .tab {
            flex: 1;
            padding: 10px;
            border: none;
            background: transparent;
            cursor: pointer;
            border-radius: 6px;
            font-size: 14px;
            font-weight: 500;
            color: #6b7280;
            transition: all 0.2s;
        }
        .tab.active {
            background: white;
            color: #374151;
            box-shadow: 0 1px 3px rgba(0,0,0,0.1);
        }
        .tab-content { display: none; }
        .tab-content.active { display: block; }
    </style>
</head>
<body>
    <div class="login-container">
        <h1>Blossom Admin</h1>
        <p class="subtitle">Authenticate with your Nostr key</p>

        <div class="tabs">
            <button class="tab active" onclick="switchTab('nip07')">Browser Extension</button>
            <button class="tab" onclick="switchTab('nip46')">Remote Signer</button>
            <button class="tab" onclick="switchTab('manual')">Manual</button>
        </div>

        <!-- NIP-07 Tab -->
        <div id="tab-nip07" class="tab-content active">
            <button id="nip07-login" class="btn btn-primary" onclick="loginWithNip07()">
                Login with NIP-07 Extension
            </button>
            <p class="hint" style="text-align: center; margin-top: 10px;">
                Works with nos2x, Alby, Nostr Connect, etc.
            </p>
        </div>

        <!-- NIP-46 Tab -->
        <div id="tab-nip46" class="tab-content">
            <div class="input-group">
                <label for="bunker-uri">Bunker URI or Nostr Connect URI</label>
                <input type="text" id="bunker-uri" placeholder="bunker://... or nostr+connect://...">
                <p class="hint">Paste your connection URI from nsecBunker, Amber, or another NIP-46 signer</p>
            </div>
            <button id="nip46-login" class="btn btn-bunker" onclick="loginWithNip46()" style="margin-top: 15px;">
                Connect to Signer
            </button>
        </div>

        <!-- Manual Tab -->
        <div id="tab-manual" class="tab-content">
            <div class="input-group">
                <label for="auth-event">Signed Auth Event (Base64)</label>
                <textarea id="auth-event" placeholder="Paste base64-encoded signed kind 24242 event..."
                    style="width: 100%; height: 100px; padding: 10px; border: 1px solid #d1d5db; border-radius: 8px; font-family: monospace; font-size: 12px; resize: vertical;"></textarea>
                <p class="hint">Generate with: t=admin, server=` + html.EscapeString(serverName) + `, expiration=5min from now. Works once.</p>
            </div>
            <button class="btn btn-primary" onclick="loginWithEvent()" style="margin-top: 15px;">
                Login
            </button>
        </div>

        <div id="status" class="status hidden"></div>

        <div class="admin-pubkey">
            Authorized admin: ` + adminPubkey[:16] + `...` + adminPubkey[len(adminPubkey)-8:] + `
        </div>
    </div>

    <script>
        const ADMIN_PUBKEY = '` + adminPubkey + `';
        const SERVER_NAME = '` + template.JSEscapeString(serverName) + `';
        let nip46State = null;

        function switchTab(tabName) {
            document.querySelectorAll('.tab').forEach(t => t.classList.remove('active'));
            document.querySelectorAll('.tab-content').forEach(t => t.classList.remove('active'));
            document.querySelector('.tab:nth-child(' + ({'nip07': 1, 'nip46': 2, 'manual': 3}[tabName]) + ')').classList.add('active');
            document.getElementById('tab-' + tabName).classList.add('active');
            hideStatus();
        }

        function showStatus(message, type) {
            const status = document.getElementById('status');
            status.textContent = message;
            status.className = 'status ' + type;
        }

        function hideStatus() {
            document.getElementById('status').className = 'status hidden';
        }

        // ============ NIP-07 Login ============
        async function loginWithNip07() {
            const btn = document.getElementById('nip07-login');
            btn.disabled = true;
            btn.textContent = 'Connecting...';

            try {
                if (!window.nostr) {
                    throw new Error('No NIP-07 extension found. Install nos2x, Alby, or similar.');
                }

                const pubkey = await window.nostr.getPublicKey();
                if (pubkey !== ADMIN_PUBKEY) {
                    throw new Error('Your pubkey is not authorized as admin.');
                }

                btn.textContent = 'Signing...';
                const signedEvent = await window.nostr.signEvent(createAuthEvent());
                const eventBase64 = btoa(JSON.stringify(signedEvent));
                await submitLogin(eventBase64);

            } catch (err) {
                showStatus(err.message, 'error');
                btn.disabled = false;
                btn.textContent = 'Login with NIP-07 Extension';
            }
        }

        // ============ NIP-46 Login ============
        async function loginWithNip46() {
            const btn = document.getElementById('nip46-login');
            const uriInput = document.getElementById('bunker-uri').value.trim();

            if (!uriInput) {
                showStatus('Please enter a bunker or nostr+connect URI', 'error');
                return;
            }

            btn.disabled = true;
            btn.textContent = 'Connecting...';

            try {
                const connInfo = parseNip46Uri(uriInput);
                showStatus('Connecting to relay: ' + connInfo.relay, 'info');

                // Generate ephemeral keypair for this session
                const clientPrivkey = generatePrivateKey();
                const clientPubkey = getPublicKey(clientPrivkey);

                // Connect to relay
                const ws = new WebSocket(connInfo.relay);

                await new Promise((resolve, reject) => {
                    ws.onopen = resolve;
                    ws.onerror = () => reject(new Error('Failed to connect to relay'));
                    setTimeout(() => reject(new Error('Connection timeout')), 10000);
                });

                showStatus('Connected! Requesting signature...', 'info');

                // Subscribe to responses
                const subId = generateSubId();
                ws.send(JSON.stringify(['REQ', subId, {
                    kinds: [24133],
                    '#p': [clientPubkey],
                    since: Math.floor(Date.now() / 1000) - 10
                }]));

                // Create the auth event to be signed
                const authEvent = createAuthEvent();
                authEvent.pubkey = connInfo.remotePubkey;

                // Send sign_event request
                const requestId = crypto.randomUUID();
                const request = {
                    id: requestId,
                    method: 'sign_event',
                    params: [JSON.stringify(authEvent)]
                };

                const encryptedContent = await nip04Encrypt(
                    clientPrivkey,
                    connInfo.remotePubkey,
                    JSON.stringify(request)
                );

                const requestEvent = {
                    kind: 24133,
                    pubkey: clientPubkey,
                    created_at: Math.floor(Date.now() / 1000),
                    tags: [['p', connInfo.remotePubkey]],
                    content: encryptedContent
                };

                const signedRequest = await signEvent(requestEvent, clientPrivkey);
                ws.send(JSON.stringify(['EVENT', signedRequest]));

                btn.textContent = 'Waiting for signer...';

                // Wait for response
                const response = await new Promise((resolve, reject) => {
                    const timeout = setTimeout(() => {
                        reject(new Error('Signer timeout - check your signer app'));
                    }, 60000);

                    ws.onmessage = async (msg) => {
                        try {
                            const data = JSON.parse(msg.data);
                            if (data[0] === 'EVENT' && data[2]?.kind === 24133) {
                                const evt = data[2];
                                if (evt.pubkey === connInfo.remotePubkey) {
                                    const decrypted = await nip04Decrypt(
                                        clientPrivkey,
                                        connInfo.remotePubkey,
                                        evt.content
                                    );
                                    const resp = JSON.parse(decrypted);
                                    if (resp.id === requestId) {
                                        clearTimeout(timeout);
                                        ws.close();
                                        resolve(resp);
                                    }
                                }
                            }
                        } catch (e) {
                            console.error('Parse error:', e);
                        }
                    };
                });

                if (response.error) {
                    throw new Error(response.error.message || 'Signer rejected request');
                }

                const signedEvent = typeof response.result === 'string'
                    ? JSON.parse(response.result)
                    : response.result;

                const eventBase64 = btoa(JSON.stringify(signedEvent));
                await submitLogin(eventBase64);

            } catch (err) {
                showStatus(err.message, 'error');
                btn.disabled = false;
                btn.textContent = 'Connect to Signer';
            }
        }

        function parseNip46Uri(uri) {
            // Handle both bunker:// and nostr+connect:// formats
            let url;
            if (uri.startsWith('bunker://')) {
                url = new URL(uri.replace('bunker://', 'https://'));
            } else if (uri.startsWith('nostr+connect://')) {
                url = new URL(uri.replace('nostr+connect://', 'https://'));
            } else {
                throw new Error('Invalid URI format. Use bunker:// or nostr+connect://');
            }

            const remotePubkey = url.hostname || url.pathname.replace(/^\/+/, '');
            const relay = url.searchParams.get('relay');
            const secret = url.searchParams.get('secret');

            if (!remotePubkey || remotePubkey.length !== 64) {
                throw new Error('Invalid pubkey in URI');
            }
            if (!relay) {
                throw new Error('No relay specified in URI');
            }

            return { remotePubkey, relay, secret };
        }

        // ============ Manual Login ============
        async function loginWithEvent() {
            const eventBase64 = document.getElementById('auth-event').value.trim();
            if (!eventBase64) {
                showStatus('Please paste a signed auth event', 'error');
                return;
            }
            await submitLogin(eventBase64);
        }

        // ============ Common Functions ============
        function createAuthEvent() {
            return {
                kind: 24242,
                created_at: Math.floor(Date.now() / 1000),
                tags: [
                    ['t', 'admin'],
                    ['server', SERVER_NAME],
                    ['expiration', String(Math.floor(Date.now() / 1000) + 300)]
                ],
                content: ''
            };
        }

        async function submitLogin(eventBase64) {
            try {
                const resp = await fetch('/admin/api/login', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ auth_event: eventBase64 })
                });

                const data = await resp.json();
                if (!resp.ok) {
                    throw new Error(data.message || 'Login failed');
                }

                showStatus('Login successful! Redirecting...', 'success');
                setTimeout(() => { window.location.href = '/admin/'; }, 1000);

            } catch (err) {
                showStatus(err.message, 'error');
                resetButtons();
            }
        }

        function resetButtons() {
            const nip07Btn = document.getElementById('nip07-login');
            const nip46Btn = document.getElementById('nip46-login');
            if (nip07Btn) {
                nip07Btn.disabled = false;
                nip07Btn.textContent = 'Login with NIP-07 Extension';
            }
            if (nip46Btn) {
                nip46Btn.disabled = false;
                nip46Btn.textContent = 'Connect to Signer';
            }
        }

        // ============ Crypto Helpers ============
        function generatePrivateKey() {
            const bytes = new Uint8Array(32);
            crypto.getRandomValues(bytes);
            return bytesToHex(bytes);
        }

        function getPublicKey(privkey) {
            const privBytes = hexToBytes(privkey);
            const pubBytes = nobleSecp256k1.getPublicKey(privBytes, true).slice(1);
            return bytesToHex(pubBytes);
        }

        function generateSubId() {
            return Math.random().toString(36).substring(2, 10);
        }

        async function signEvent(event, privkey) {
            event.id = await getEventHash(event);
            const sig = await nobleSecp256k1.sign(
                hexToBytes(event.id),
                hexToBytes(privkey)
            );
            event.sig = bytesToHex(sig.toCompactRawBytes());
            return event;
        }

        async function getEventHash(event) {
            const serialized = JSON.stringify([
                0,
                event.pubkey,
                event.created_at,
                event.kind,
                event.tags,
                event.content
            ]);
            const hash = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(serialized));
            return bytesToHex(new Uint8Array(hash));
        }

        // NIP-04 encryption (simplified - uses Web Crypto)
        async function nip04Encrypt(privkey, pubkey, text) {
            const sharedSecret = nobleSecp256k1.getSharedSecret(hexToBytes(privkey), '02' + pubkey);
            const key = await crypto.subtle.importKey(
                'raw',
                sharedSecret.slice(1, 33),
                { name: 'AES-CBC' },
                false,
                ['encrypt']
            );
            const iv = crypto.getRandomValues(new Uint8Array(16));
            const encrypted = await crypto.subtle.encrypt(
                { name: 'AES-CBC', iv },
                key,
                new TextEncoder().encode(text)
            );
            return btoa(String.fromCharCode(...new Uint8Array(encrypted))) + '?iv=' + btoa(String.fromCharCode(...iv));
        }

        async function nip04Decrypt(privkey, pubkey, data) {
            const [encryptedB64, ivB64] = data.split('?iv=');
            const sharedSecret = nobleSecp256k1.getSharedSecret(hexToBytes(privkey), '02' + pubkey);
            const key = await crypto.subtle.importKey(
                'raw',
                sharedSecret.slice(1, 33),
                { name: 'AES-CBC' },
                false,
                ['decrypt']
            );
            const encrypted = Uint8Array.from(atob(encryptedB64), c => c.charCodeAt(0));
            const iv = Uint8Array.from(atob(ivB64), c => c.charCodeAt(0));
            const decrypted = await crypto.subtle.decrypt(
                { name: 'AES-CBC', iv },
                key,
                encrypted
            );
            return new TextDecoder().decode(decrypted);
        }

        function hexToBytes(hex) {
            const bytes = new Uint8Array(hex.length / 2);
            for (let i = 0; i < bytes.length; i++) {
                bytes[i] = parseInt(hex.substr(i * 2, 2), 16);
            }
            return bytes;
        }

        function bytesToHex(bytes) {
            return Array.from(bytes).map(b => b.toString(16).padStart(2, '0')).join('');
        }

        // Check if already logged in
        async function checkSession() {
            try {
                const resp = await fetch('/admin/api/session');
                const data = await resp.json();
                if (data.authenticated) {
                    window.location.href = '/admin/';
                }
            } catch (e) {}
        }

        checkSession();
    </script>
</body>
</html>`
}
