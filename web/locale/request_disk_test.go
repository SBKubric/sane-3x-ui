package locale

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nicksnyder/go-i18n/v2/i18n"
)

func TestDiskLocaleRequestIsolation(t *testing.T) {
	t.Chdir("../..") // LocalizerMiddleware reads web/translation from the repository root.
	const key = "menu.theme"

	router := gin.New()
	router.Use(LocalizerMiddleware())
	serve := func(path, lang, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Language", lang)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("%s (%s): got %d %q, want 200 %q", path, lang, rec.Code, rec.Body.String(), want)
		}
	}

	router.GET("/:id", func(c *gin.Context) {
		id := c.Param("id")
		want := map[string]string{"a": "Тема", "b": "Theme"}[id]
		value, _ := c.Get("localizer")
		localizer, ok := value.(*i18n.Localizer)
		if !ok || localizer == nil {
			t.Fatalf("%s: expected a non-nil localizer, got %T", id, value)
		}
		if got, err := localizer.Localize(&i18n.LocalizeConfig{MessageID: key}); err != nil || got != want {
			t.Fatalf("%s: localizer returned %q, %v; want %q, nil", id, got, err, want)
		}

		value, _ = c.Get("I18n")
		translate, ok := value.(func(I18nType, string, ...string) string)
		if !ok || translate == nil {
			t.Fatalf("%s: expected a non-nil I18n function, got %T", id, value)
		}
		if id == "a" {
			if got := translate(Web, key); got != want {
				t.Fatalf("a before b: I18n returned %q, want %q", got, want)
			}
			// Complete B while A still holds its original translation function.
			serve("/b", "en", "Theme")
		}
		c.String(http.StatusOK, "%s", translate(Web, key))
	})

	serve("/a", "ru", "Тема")
}
