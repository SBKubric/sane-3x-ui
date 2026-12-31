package web

import (
	"github.com/coinman-dev/3ax-ui/v2/web/locale"
	"github.com/gin-gonic/gin"
)

// UseRequestLocale registers request localization before routes are added.
// Defer the returned function during router setup so it can bind the final
// Gin renderer after the router has selected its embedded or disk templates.
func UseRequestLocale(engine *gin.Engine) func() {
	engine.Use(locale.EmbeddedLocalizerMiddleware(i18nFS))
	return func() { locale.BindHTMLRenderer(engine) }
}
