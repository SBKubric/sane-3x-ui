package main

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReportDeadlinePreservesLateTrailers(t *testing.T) {
	for _, tc := range []struct{ name, declared, late string }{
		{"empty", "", ""},
		{"declared", "Trailer: Content-Type\r\n", "Content-Type"},
		{"undeclared type", "", "Content-Type"},
		{"undeclared encoding", "", "Content-Encoding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "POST /agent/v1/heartbeat HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n" + tc.declared + "\r\n2\r\n{}\r\n0\r\n"
			if tc.late != "" {
				wire += tc.late + ": unwanted\r\n"
			}
			req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(wire + "\r\n")))
			if err != nil {
				t.Fatal(err)
			}
			defer req.Body.Close()
			var invoked bool
			withReportTimeout(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				invoked = true
				if _, ok := r.Context().Deadline(); !ok {
					t.Fatal("deadline missing")
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Fatal(err)
				}
				if tc.late != "" && r.Trailer.Get(tc.late) != "unwanted" {
					t.Fatal("handler lost a representation trailer")
				}
			})).ServeHTTP(httptest.NewRecorder(), req)
			if !invoked {
				t.Fatal("handler not invoked")
			}
		})
	}
}
