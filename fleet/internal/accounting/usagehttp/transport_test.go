package usagehttp_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagehttp"
)

func TestStrictTransport(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*http.Request)
	}{
		{"method", func(r *http.Request) { r.Method = http.MethodGet }},
		{"slash", func(r *http.Request) { r.URL.Path += "/" }},
		{"escaped", func(r *http.Request) { r.URL.RawPath = "/agent/v1/usage/%62atch" }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "alias=private" }},
		{"empty-query", func(r *http.Request) { r.URL.ForceQuery = true }},
		{"rewritten-target", func(r *http.Request) { r.RequestURI = "https://example.invalid" + path }},
		{"missing-type", func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"duplicate-type", func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }},
		{"list-type", func(r *http.Request) { r.Header.Set("Content-Type", "application/json,text/plain") }},
		{"parameter", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") }},
		{"encoding", func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }},
		{"empty-encoding", func(r *http.Request) { r.Header.Set("Content-Encoding", "") }},
		{"declared-trailer", func(r *http.Request) { r.Trailer = http.Header{"Content-Type": nil} }},
		{"truncated", func(r *http.Request) { r.ContentLength++ }},
		{"missing-body", func(r *http.Request) { r.Body = nil }},
		{"oversize-declared", func(r *http.Request) { r.ContentLength = 1<<20 + 1 }},
		{"oversize-stream", func(r *http.Request) {
			r.ContentLength = -1
			r.Body = io.NopCloser(strings.NewReader(body + strings.Repeat(" ", 1<<20-len(body)+1)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request()
			tc.alter(r)
			w := httptest.NewRecorder()
			usagehttp.New(unexpected(t), allow).ServeHTTP(w, r)
			assertError(t, w, 400, "INVALID_SYNTAX")
		})
	}
}

func TestChunkedReadChecksLateTrailers(t *testing.T) {
	for _, trailer := range []string{"", "Content-Type: application/json\r\n", "Content-Encoding: gzip\r\n"} {
		raw := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\nContent-Type: application/json\r\n\r\n%x\r\n%s\r\n0\r\n%s\r\n", path, len(body), body, trailer)
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
		if err != nil {
			t.Fatal(err)
		}
		r.TLS = request().TLS
		calls := 0
		store := storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) { calls++; return 1, nil })
		w := httptest.NewRecorder()
		usagehttp.New(store, allow).ServeHTTP(w, r)
		if trailer == "" {
			if calls != 1 || w.Code != 200 {
				t.Fatal("clean chunked body rejected")
			}
		} else {
			assertError(t, w, 400, "INVALID_SYNTAX")
			if calls != 0 {
				t.Fatal("committed before checking trailers")
			}
		}
	}
}

func TestExactLimit(t *testing.T) {
	r := request()
	r.ContentLength = 1 << 20
	r.Body = io.NopCloser(strings.NewReader(body + strings.Repeat(" ", 1<<20-len(body))))
	store := storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) { return 1, nil })
	w := httptest.NewRecorder()
	usagehttp.New(store, allow).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("exact limit rejected: %d", w.Code)
	}
}
