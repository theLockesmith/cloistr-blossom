package gin

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func adminLoginPage(t *testing.T) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterAdminRoutes(r, servicesWithSessions{}, "https://"+adminTestServer, strings.Repeat("ab", 32), zap.NewNop())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("login page = %d", w.Code)
	}
	return w.Body.String()
}

// The login page offers the two ways that work: a NIP-07 browser extension,
// and pasting an event signed elsewhere. It has no remote-signer tab, and
// loads no script from another site.
func TestAdminLoginPageOffersTwoMethods(t *testing.T) {
	page := adminLoginPage(t)

	tabs := regexp.MustCompile(`<button class="tab[^"]*" onclick="switchTab\('(\w+)'\)">`).FindAllStringSubmatch(page, -1)
	var names []string
	for _, m := range tabs {
		names = append(names, m[1])
	}
	if strings.Join(names, ",") != "nip07,manual" {
		t.Errorf("login tabs = %v, want [nip07 manual]", names)
	}
	for _, gone := range []string{"nip46", "Nip46", "bunker", "Remote Signer", "nobleSecp256k1", "<script src="} {
		if strings.Contains(page, gone) {
			t.Errorf("login page still contains %q", gone)
		}
	}
	if hosts := regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*:)?//[a-z0-9.-]+[a-z0-9]`).FindAllString(page, -1); len(hosts) > 0 {
		t.Errorf("login page names other sites: %q", hosts)
	}
}

// Every button calls a function the page defines.
func TestAdminLoginPageHandlersAreDefined(t *testing.T) {
	page := adminLoginPage(t)
	calls := regexp.MustCompile(`onclick="(\w+)\(`).FindAllStringSubmatch(page, -1)
	if len(calls) == 0 {
		t.Fatal("no buttons found")
	}
	for _, m := range calls {
		if !regexp.MustCompile(`function ` + m[1] + `\(`).MatchString(page) {
			t.Errorf("button calls %s, which the page does not define", m[1])
		}
	}
}
