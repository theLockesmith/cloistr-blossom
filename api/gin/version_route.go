package gin

import (
	"git.aegis-hq.xyz/coldforge/cloistr-common/buildinfo"
	"github.com/gin-gonic/gin"
)

// mountVersion serves GET and HEAD /version.json: the commit, ref and pipeline
// this binary was built from (cloistr-common buildinfo). Public, no auth, so
// fleet probes can prove which build is running. Gin matches this static path
// ahead of the /:hash blob routes.
func mountVersion(r gin.IRoutes) {
	h := gin.WrapH(buildinfo.Handler())
	r.GET("/version.json", h)
	r.HEAD("/version.json", h)
}
