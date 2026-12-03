package gin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.aegis-hq.xyz/coldforge/cloistr-common/buildinfo"
	"github.com/gin-gonic/gin"
)

// /version.json must reach buildinfo, not the blob-by-hash catch-all that the
// real router also registers, and must never be cached.
func TestVersionJSONRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const sha = "0123456789abcdef0123456789abcdef01234567"
	prev := buildinfo.Commit
	buildinfo.Commit = sha
	t.Cleanup(func() { buildinfo.Commit = prev })

	r := gin.New()
	mountVersion(r)
	r.GET("/:hash", func(c *gin.Context) { c.Status(http.StatusNotFound) })
	r.HEAD("/:hash", func(c *gin.Context) { c.Status(http.StatusNotFound) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/version.json", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /version.json = %d, want 200", w.Code)
	}
	if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var v map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, w.Body.String())
	}
	if v["commit"] != sha {
		t.Errorf("commit = %q, want %q", v["commit"], sha)
	}
	for _, k := range []string{"ref", "pipeline", "builtAt"} {
		if _, ok := v[k]; !ok {
			t.Errorf("missing field %q in %s", k, w.Body.String())
		}
	}

	h := httptest.NewRecorder()
	r.ServeHTTP(h, httptest.NewRequest(http.MethodHead, "/version.json", nil))
	if h.Code != http.StatusOK {
		t.Errorf("HEAD /version.json = %d, want 200", h.Code)
	}
}
