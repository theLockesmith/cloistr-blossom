package gin

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// The pinned copy of @noble/secp256k1 2.0.0 index.js (see admin_assets.go).
const nobleSecp256k1SHA256 = "c5078aea2d6972ae44e6dfa3e96682c3e7d15369c565fbd09727da00e9701bd6"

var (
	// Everything in a page that makes the browser fetch something.
	pageReference = regexp.MustCompile(`<[a-zA-Z][^>]*?\s(?i:src|href|action|poster|data|srcset)\s*=\s*["']?([^"'\s>]+)` +
		`|\bimport\s+(?:[\w*{}\s,]+\s+from\s+)?["']([^"']+)["']|\bimport\(\s*["']([^"']+)["']` +
		`|url\(\s*["']?([^"')]+)|@import\s+["']([^"']+)["']` +
		`|\bfetch\(\s*["']([^"']+)["']|new\s+(?:WebSocket|Worker|EventSource)\(\s*["']([^"']+)["']`)
	// An absolute URL with a host.
	absoluteURL = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*:)?//[a-z0-9.-]+[a-z0-9]`)
)

func adminLoginRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterAdminRoutes(r, nil, strings.Repeat("ab", 32), zap.NewNop())
	return r
}

func get(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w
}

// The login page loads nothing from another site: every reference it holds is
// a path on this server, and every one of them is served.
func TestAdminLoginPageLoadsNothingFromOtherSites(t *testing.T) {
	r := adminLoginRouter(t)
	page := get(t, r, "/admin/login")
	if page.Code != http.StatusOK {
		t.Fatalf("login page = %d", page.Code)
	}
	body := page.Body.String()

	// No host is named anywhere in the page. (The NIP-46 parser rewrites a
	// bunker:// scheme to a bare "https://", which names none.)
	if hosts := absoluteURL.FindAllString(body, -1); len(hosts) > 0 {
		t.Errorf("login page names other sites: %q", hosts)
	}

	var local []string
	for _, m := range pageReference.FindAllStringSubmatch(body, -1) {
		for _, ref := range m[1:] {
			if ref == "" || strings.HasPrefix(ref, "#") || strings.HasPrefix(ref, "javascript:") {
				continue
			}
			if !strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "//") {
				t.Errorf("login page loads %q, not a path on this server", ref)
				continue
			}
			local = append(local, ref)
		}
	}
	found := false
	for _, ref := range local {
		if ref == nobleSecp256k1Path {
			found = true
		}
	}
	if !found {
		t.Errorf("login page does not import %s; references found: %q", nobleSecp256k1Path, local)
	}
	for _, ref := range local {
		if strings.HasPrefix(ref, "/admin/assets/") {
			if w := get(t, r, ref); w.Code != http.StatusOK {
				t.Errorf("GET %s = %d, want it served", ref, w.Code)
			}
		}
	}
}

// The script is the pinned copy, served as JavaScript that a browser will
// not reinterpret, without signing in.
func TestAdminLoginScriptIsThePinnedCopy(t *testing.T) {
	w := get(t, adminLoginRouter(t), nobleSecp256k1Path)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", nobleSecp256k1Path, w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("Content-Type = %q, want text/javascript (a module needs a JavaScript type)", ct)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	body, _ := io.ReadAll(w.Body)
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != nobleSecp256k1SHA256 {
		t.Errorf("served script sha256 = %s, want the pinned %s", got, nobleSecp256k1SHA256)
	}
	for _, name := range []string{"getPublicKey", "getSharedSecret", "sign"} {
		if !regexp.MustCompile(`export \{[^}]*\b` + name + `\b`).Match(body) {
			t.Errorf("script does not export %s, which the login page calls", name)
		}
	}
}
