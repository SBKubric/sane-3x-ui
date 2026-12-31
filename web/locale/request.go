package locale

import (
	"embed"
	"sync"

	"github.com/coinman-dev/3ax-ui/v2/logger"
	"github.com/gin-gonic/gin"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/text/language"
)

// EmbeddedLocalizerMiddleware uses the application's translations regardless of
// the working directory. Its bundle is independent of the Telegram localizer.
func EmbeddedLocalizerMiddleware(files embed.FS) gin.HandlerFunc {
	return requestLocalizer(func(bundle *i18n.Bundle) error {
		return parseTranslationFiles(files, bundle)
	})
}

type translator func(key string, params ...string) string

func requestLocalizer(load func(*i18n.Bundle) error) gin.HandlerFunc {
	// Each middleware instance publishes its own immutable bundle after its
	// first load. No lock is held while a handler or template runs.
	bundle := sync.OnceValue(func() *i18n.Bundle {
		b := i18n.NewBundle(language.AmericanEnglish)
		b.RegisterUnmarshalFunc("toml", toml.Unmarshal)
		if err := load(b); err != nil {
			logger.Warning("i18n lazy load failed:", err)
		}
		return b
	})
	return func(c *gin.Context) {
		lang := c.GetHeader("Accept-Language")
		if cookie, err := c.Request.Cookie("lang"); err == nil {
			lang = cookie.Value
		}
		localizer := i18n.NewLocalizer(bundle(), lang)
		translate := func(key string, params ...string) string {
			msg, err := localizer.Localize(&i18n.LocalizeConfig{
				MessageID:    key,
				TemplateData: createTemplateData(params),
			})
			if err != nil {
				logger.Errorf("Failed to localize message: %v", err)
				return ""
			}
			return msg
		}
		c.Set("localizer", localizer)
		c.Set("I18n", func(kind I18nType, key string, params ...string) string {
			if kind != Web {
				logger.Errorf("Invalid type for request I18n: %s", kind)
				return ""
			}
			return translate(key, params...)
		})
		writer := c.Writer
		c.Writer = &localizedWriter{ResponseWriter: writer, translate: translate}
		defer func() { c.Writer = writer }()
		c.Next()
	}
}
