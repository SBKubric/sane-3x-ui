package locale

import (
	"html/template"
	"maps"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/render"
)

// Gin passes the response writer, not the context, to render.Render. Carry the
// request's translator through that interface without changing template data.
type localizedWriter struct {
	gin.ResponseWriter
	translate translator
}

func (w *localizedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func writerTranslator(w http.ResponseWriter) translator {
	for {
		if localized, ok := w.(*localizedWriter); ok {
			return localized.translate
		}
		// Middleware wrapping the writer after locale registration must expose
		// its underlying writer, as it would for http.ResponseController.
		outer, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return func(key string, _ ...string) string { return key }
		}
		w = outer.Unwrap()
	}
}

// BindHTMLRenderer adapts the chosen Gin renderer before the engine is served.
// This preserves Gin's existing template sources and debug reload behavior.
func BindHTMLRenderer(engine *gin.Engine) {
	switch source := engine.HTMLRender.(type) {
	case render.HTMLProduction:
		r := &localizedHTMLRenderer{}
		// The prototype is never executed. Each clone is used by only one
		// render at a time, and its FuncMap stays fixed after creation.
		r.pool.New = func() any {
			entry := new(templateInstance)
			entry.template = template.Must(source.Template.Clone()).Funcs(template.FuncMap{"i18n": entry.i18n})
			return entry
		}
		engine.HTMLRender = r
	case render.HTMLDebug:
		engine.HTMLRender = &localizedHTMLRenderer{debug: &source}
	}
}

type templateInstance struct {
	template  *template.Template
	translate translator
}

func (entry *templateInstance) i18n(key string, params ...string) string {
	return entry.translate(key, params...)
}

type localizedHTMLRenderer struct {
	debug *render.HTMLDebug
	pool  sync.Pool // Reuse is independent of request language strings.
}

func (r *localizedHTMLRenderer) Instance(name string, data any) render.Render {
	return localizedHTML{renderer: r, name: name, data: data}
}

type localizedHTML struct {
	renderer *localizedHTMLRenderer
	name     string
	data     any
}

func (h localizedHTML) Render(w http.ResponseWriter) error {
	translate := writerTranslator(w)
	if h.renderer.debug != nil {
		debug := *h.renderer.debug
		debug.FuncMap = maps.Clone(debug.FuncMap)
		if debug.FuncMap == nil {
			debug.FuncMap = make(template.FuncMap)
		}
		debug.FuncMap["i18n"] = translate
		return debug.Instance(h.name, h.data).Render(w)
	}

	entry := h.renderer.pool.Get().(*templateInstance)
	entry.translate = translate
	defer func() {
		entry.translate = nil
		h.renderer.pool.Put(entry)
	}()
	return (render.HTML{Template: entry.template, Name: h.name, Data: h.data}).Render(w)
}

func (h localizedHTML) WriteContentType(w http.ResponseWriter) {
	(render.HTML{}).WriteContentType(w)
}
