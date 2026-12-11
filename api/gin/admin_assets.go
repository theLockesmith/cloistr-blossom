package gin

import (
	"embed"
	"net/http"

	"github.com/gin-gonic/gin"
)

// adminAssets holds the scripts the admin login page needs, built into the
// binary and served from this server, so the page loads nothing from another
// site.
//
// noble-secp256k1-2.0.0.js is index.js from the npm package
// @noble/secp256k1 2.0.0, unmodified (package integrity
// sha512-rUGBd95e2a45rlmFTqQJYEFA4/gdIARFfuTuTqLglz0PZ6AKyzyXsEZZq7UZn8hZsvaBgpCzKKBJizT2cJERXw==,
// file sha256 c5078aea2d6972ae44e6dfa3e96682c3e7d15369c565fbd09727da00e9701bd6).
// Its licence is LICENSE-noble-secp256k1 beside it.
//
//go:embed admin_assets
var adminAssets embed.FS

// nobleSecp256k1Path is where the login page imports the library from. The
// version is in the name, so a new version gets a new URL and the long cache
// lifetime below is safe.
const (
	nobleSecp256k1File = "noble-secp256k1-2.0.0.js"
	nobleSecp256k1Path = "/admin/assets/" + nobleSecp256k1File
)

// serveAdminScript serves one embedded script.
func serveAdminScript(name string) gin.HandlerFunc {
	body, err := adminAssets.ReadFile("admin_assets/" + name)
	if err != nil {
		panic("admin asset missing from the build: " + name)
	}
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
		c.Data(http.StatusOK, "text/javascript; charset=utf-8", body)
	}
}
