package web

import (
	"context"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/web/controller"
	"github.com/coinman-dev/3ax-ui/v2/web/locale"
	"github.com/coinman-dev/3ax-ui/v2/web/service"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"
	"github.com/nicksnyder/go-i18n/v2/i18n"
)

func localeTemplateFuncs() template.FuncMap {
	return template.FuncMap{"i18n": func(key string, params ...string) string {
		return locale.I18n(locale.Web, key, params...)
	}}
}

func TestTemplateLocale_RequestIsolation(t *testing.T) {
	ru := readBundle(t, "translate.ru_RU.toml")["menu.theme"]
	en := readBundle(t, "translate.en_US.toml")["menu.theme"]
	if ru == "" || en == "" || ru == en {
		t.Fatal("menu.theme needs distinct Russian and English translations")
	}
	const (
		ruMessage = "Пользовательский geo-файл «geo==fixture» удалён"
		enMessage = "Custom geo file “geo==fixture” deleted"
	)
	type request struct {
		header, cookie, theme, other, message string
	}
	russian := request{"ru-RU, en-US;q=0.5", "", ru, en, ruMessage}
	englishCookie := request{"ru-RU", "en-US", en, ru, enMessage}
	fallback := request{"und", "", en, ru, enMessage}
	check := func(t *testing.T, id string, w *httptest.ResponseRecorder, want request) {
		t.Helper()
		body := w.Body.String()
		has := func(label string) bool { return strings.Contains(body, "<span>"+label+"</span>") }
		if w.Code != http.StatusOK || !has(want.theme) || has(want.other) {
			t.Errorf("%s: want HTTP 200 and menu.theme %q only; got HTTP %d: %s", id, want.theme, w.Code, body)
		}
		if got := w.Header().Get("X-Test-Translation"); got != want.message {
			t.Errorf("%s: controller.I18nWeb got %q; want %q", id, got, want.message)
		}
		if got := w.Header().Get("X-Test-Localizer"); got != want.theme {
			t.Errorf("%s: context localizer got %q; want %q", id, got, want.theme)
		}
	}

	for _, mode := range []string{"parallel-cold", "sequential", "overlap", "parallel-cold-after-debug-reload"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "parallel-cold-after-debug-reload" {
				t.Run("debug-reload", checkTemplateLocaleDebugReload)
			}
			// Use a fresh middleware instance in the ordinary package cwd, even
			// after the prior router has loaded its bundle and initialized the bot.
			r := gin.New()
			bind := UseRequestLocale(r)
			funcs := localeTemplateFuncs()
			r.SetFuncMap(funcs)
			tpl, err := new(Server).getHtmlTemplate(funcs)
			if err != nil {
				t.Fatal(err)
			}
			r.SetHTMLTemplate(tpl)
			bind()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			enteredA, doneA, doneB := make(chan struct{}), make(chan struct{}), make(chan struct{})
			r.GET("/:id", func(c *gin.Context) {
				if c.Param("id") == "A" {
					close(enteredA)
					if mode == "overlap" {
						select {
						case <-doneB:
						case <-ctx.Done():
							return
						}
					}
				}
				c.Header("X-Test-Translation", controller.I18nWeb(c, "pages.index.customGeoToastDelete", "fileName==geo==fixture"))
				value, _ := c.Get("localizer")
				if l, ok := value.(*i18n.Localizer); ok {
					msg, _ := l.Localize(&i18n.LocalizeConfig{MessageID: "menu.theme"})
					c.Header("X-Test-Localizer", msg)
				}
				c.HTML(http.StatusOK, "component/themeSwitchTemplate", gin.H{})
			})

			serve := func(id string, input request, w *httptest.ResponseRecorder) {
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/"+id, nil)
				req.Header.Set("Accept-Language", input.header)
				if input.cookie != "" {
					req.AddCookie(&http.Cookie{Name: "lang", Value: input.cookie})
				}
				r.ServeHTTP(w, req)
			}
			if strings.HasPrefix(mode, "parallel-cold") {
				inputs := []request{russian, englishCookie, fallback}
				var workers sync.WaitGroup
				start := make(chan struct{})
				responses := make([]*httptest.ResponseRecorder, 12)
				for i := range responses {
					responses[i] = httptest.NewRecorder()
					workers.Go(func() {
						<-start
						serve("parallel", inputs[i%len(inputs)], responses[i])
					})
				}
				close(start)
				workers.Wait()
				for i, w := range responses {
					check(t, "parallel", w, inputs[i%len(inputs)])
				}
				return
			}

			wait := func(stage string, ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("%s: %v", stage, ctx.Err())
				}
			}
			a, b := httptest.NewRecorder(), httptest.NewRecorder()
			var workers sync.WaitGroup
			defer func() {
				cancel()
				workers.Wait()
			}()
			workers.Go(func() {
				defer close(doneA)
				serve("A", russian, a)
			})
			wait("A entered", enteredA)
			if mode == "sequential" {
				wait("A rendered", doneA)
			}
			workers.Go(func() {
				defer close(doneB)
				serve("B", englishCookie, b)
			})
			wait("B rendered", doneB)
			wait("A rendered", doneA)
			check(t, "B", b, englishCookie)
			check(t, "A", a, russian)
		})
	}
}

type testBotLanguage string

func (l testBotLanguage) GetTgLang() (string, error) { return string(l), nil }

func TestTemplateLocale_DebugReload(t *testing.T) {
	checkTemplateLocaleDebugReload(t)
}

func checkTemplateLocaleDebugReload(t *testing.T) {
	// Disk template edits are made only in the test's own temporary directory.
	t.Helper()
	file := filepath.Join(t.TempDir(), "locale.tmpl")
	writeTemplate := func(prefix string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(prefix+`{{ i18n "menu.theme" }}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeTemplate("before: ")
	if err := locale.InitLocalizer(i18nFS, testBotLanguage("ru-RU")); err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	bind := UseRequestLocale(r)
	// This is the renderer Gin's LoadHTMLFiles installs in debug mode; keep
	// the test independent of Gin's process-wide mode setting.
	r.HTMLRender = render.HTMLDebug{Files: []string{file}, FuncMap: localeTemplateFuncs()}
	bind()
	r.GET("/", func(c *gin.Context) {
		c.HTML(http.StatusOK, "locale.tmpl", gin.H{})
	})
	check := func(lang, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Language", lang)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if got := w.Body.String(); w.Code != http.StatusOK || got != want {
			t.Errorf("%s: got HTTP %d %q; want HTTP 200 %q", lang, w.Code, got, want)
		}
	}
	check("ru-RU", "before: Тема")
	writeTemplate("after: ")
	check("en-US", "after: Theme")
	if got := new(service.Tgbot).I18nBot("menu.theme"); got != "Тема" {
		t.Errorf("bot must retain its configured Russian locale after the English request, got %q", got)
	}
}
