package sub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	webpkg "github.com/coinman-dev/3ax-ui/v2/web"
	"github.com/coinman-dev/3ax-ui/v2/web/locale"
	"github.com/gin-gonic/gin"
)

func TestSubscriptionTemplateLocale_RequestIsolation(t *testing.T) {
	r := gin.New()
	bind := webpkg.UseRequestLocale(r)
	r.SetFuncMap(map[string]any{"i18n": func(key string, params ...string) string {
		return locale.I18n(locale.Web, key, params...)
	}})
	if err := setEmbeddedTemplates(r); err != nil {
		t.Fatal(err)
	}
	bind()
	enteredA, doneA, doneB := make(chan struct{}), make(chan struct{}), make(chan struct{})
	cancel := make(chan struct{})
	r.GET("/:id", func(c *gin.Context) {
		if c.Param("id") == "A" {
			close(enteredA)
			select {
			case <-doneB:
			case <-cancel:
				return
			}
		}
		c.HTML(http.StatusOK, "component/themeSwitchTemplate", gin.H{})
	})
	wait := func(stage string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", stage)
		}
	}
	start := func(id string, done chan struct{}) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/"+id, nil)
		req.Header.Set("Accept-Language", "ru-RU")
		if id == "B" {
			req.AddCookie(&http.Cookie{Name: "lang", Value: "en-US"})
		}
		w := httptest.NewRecorder()
		go func() {
			defer close(done)
			r.ServeHTTP(w, req)
		}()
		return w
	}
	var b *httptest.ResponseRecorder
	a := start("A", doneA)
	defer func() {
		close(cancel)
		<-doneA
		if b != nil {
			<-doneB
		}
	}()
	wait("A entered", enteredA)
	b = start("B", doneB)
	wait("B rendered", doneB)
	wait("A rendered", doneA)
	check := func(id string, w *httptest.ResponseRecorder, want, other string) {
		t.Helper()
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, "<span>"+want+"</span>") || strings.Contains(body, "<span>"+other+"</span>") {
			t.Errorf("%s: want HTTP 200 and only theme %q (not %q); got HTTP %d, want present=%t, other present=%t", id, want, other, w.Code,
				strings.Contains(body, "<span>"+want+"</span>"), strings.Contains(body, "<span>"+other+"</span>"))
		}
	}
	check("B", b, "Theme", "Тема")
	check("A", a, "Тема", "Theme")
	req := httptest.NewRequest(http.MethodGet, "/fallback", nil)
	req.Header.Set("Accept-Language", "und")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	check("fallback", w, "Theme", "Тема")
}
