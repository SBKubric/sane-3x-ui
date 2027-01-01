//go:build fleet_descriptor_handoff && fleet_publication_pg

// Copyright (c) 2026 The 3x-ui authors. All rights reserved.
//
// Starts the dedicated feed-lab child process (trusted synthetic fixture only)
// inside the already network-isolated disposable container and talks to it over
// verified loopback TLS 1.3. Failures use fixed messages; no child output, error
// text, request or response value is ever reported.

package descriptorhandoff_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	feedProcPath    = "/tmp/fleet-feed-lab"
	feedProcReadyTO = 15 * time.Second
	feedProcStopTO  = 10 * time.Second
	feedProcReqTO   = 4 * time.Second
	feedProcDenied  = `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}`
	feedProcUnavail = `{"code":"UNTRUSTED_SNAPSHOT","message":"Subscription unavailable","retryable":true}`
)

// feedProcInput mirrors the server packet exactly: same fields, same order.
type feedProcInput struct {
	OwnerID        string
	TargetID       string
	SubscriptionID string
	Key            []byte
	SealKey        []byte
	Probe          string
	Now            time.Time
	Base64         bool
}

type feedProcReady struct {
	Port int
	Cert []byte
}

// feedProcCount counts and discards bytes; it never retains child output.
type feedProcCount struct {
	mu sync.Mutex
	n  int
}

func (c *feedProcCount) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.n += len(p)
	c.mu.Unlock()
	return len(p), nil
}

func (c *feedProcCount) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func startFeedProcess(t *testing.T, ctx context.Context, sub string, sealKey []byte, now time.Time, b64 bool, body string) (check func(int), stop func()) {
	t.Helper()
	check, _, stop = startDualFeedProcess(t, ctx, sub, sealKey, now, b64, body)
	return check, stop
}

// startDualFeedProcess starts one child and returns list (/sub, expecting body)
// and config (/json, expecting the body given per call) checkers.
func startDualFeedProcess(t *testing.T, ctx context.Context, sub string, sealKey []byte, now time.Time, b64 bool, body string) (list func(int), config func(int, string), stop func()) {
	t.Helper()
	vlist, config, stop := startVariableFeedProcess(t, ctx, sub, sealKey, now, b64)
	list = func(want int) {
		t.Helper()
		vlist(want, body)
	}
	return list, config, stop
}

// startVariableFeedProcess starts one child and returns list (/sub) and config
// (/json) checkers; the expected body is given per call.
func startVariableFeedProcess(t *testing.T, ctx context.Context, sub string, sealKey []byte, now time.Time, b64 bool) (list func(int, string), config func(int, string), stop func()) {
	t.Helper()
	return startUsageFeedProcess(t, ctx, sub, sealKey, now, b64, func() string { return finiteHeader })
}

// startUsageFeedProcess is startVariableFeedProcess with the expected
// Subscription-Userinfo value supplied per successful (200) response; userinfo
// is never evaluated for failure expectations.
func startUsageFeedProcess(t *testing.T, ctx context.Context, sub string, sealKey []byte, now time.Time, b64 bool, userinfo func() string) (list func(int, string), config func(int, string), stop func()) {
	t.Helper()
	line, err := json.Marshal(feedProcInput{OwnerID: catOwnerA, TargetID: catTargetA, SubscriptionID: sub,
		Key: catDirKey(), SealKey: sealKey, Probe: catDirProbe, Now: now.UTC(), Base64: b64})
	if err != nil || len(line)+1 > 8192 {
		t.Fatal("feed process input could not be encoded")
	}
	line = append(line, '\n')

	pctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	cmd := exec.CommandContext(pctx, feedProcPath)
	cmd.Env = []string{"FLEET_FEED_LAB=yes"}
	cmd.WaitDelay = 2 * time.Second
	stderr := &feedProcCount{}
	cmd.Stderr = stderr
	stdin, err1 := cmd.StdinPipe()
	stdout, err2 := cmd.StdoutPipe()
	if err1 != nil || err2 != nil {
		cancel()
		t.Fatal("feed process pipes failed")
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal("feed process did not start")
	}

	// fail kills and reaps the child without reading any of its output.
	var readyCh chan struct{}
	fail := func(msg string) {
		cancel()
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if readyCh != nil {
			select {
			case <-readyCh:
			case <-time.After(feedProcStopTO):
			}
		}
		_ = cmd.Wait()
		t.Fatal(msg)
	}

	if _, err := stdin.Write(line); err != nil {
		fail("feed process input was refused")
	}

	br := bufio.NewReaderSize(stdout, 1<<16)
	type readyRes struct {
		line []byte
		err  error
	}
	resCh := make(chan readyRes, 1)
	readyCh = make(chan struct{})
	go func() {
		defer close(readyCh)
		l, err := br.ReadSlice('\n')
		resCh <- readyRes{append([]byte(nil), l...), err}
	}()
	var res readyRes
	select {
	case res = <-resCh:
	case <-time.After(feedProcReadyTO):
		fail("feed process readiness timed out")
	}
	if res.err != nil || len(res.line) < 2 {
		fail("feed process readiness failed")
	}
	var ready feedProcReady
	dec := json.NewDecoder(bytes.NewReader(res.line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ready); err != nil || dec.More() || ready.Port < 1 || ready.Port > 65535 || len(ready.Cert) == 0 {
		fail("feed process readiness was malformed")
	}
	cert, err := x509.ParseCertificate(ready.Cert)
	if err != nil {
		fail("feed process certificate was malformed")
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	// From here the child is watched: remaining stdout is counted, then reaped.
	extra := &feedProcCount{}
	done := make(chan error, 1)
	go func() {
		_, _ = io.Copy(extra, io.LimitReader(br, 1<<20))
		done <- cmd.Wait()
	}()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(ready.Port))
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: feedProcReqTO}).DialContext(c, "tcp4", addr)
		},
		TLSClientConfig:       &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, ServerName: "127.0.0.1"},
		TLSHandshakeTimeout:   feedProcReqTO,
		ResponseHeaderTimeout: feedProcReqTO,
	}
	client := &http.Client{
		Transport:     tr,
		Timeout:       feedProcReqTO,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	var once sync.Once
	stop = func() {
		once.Do(func() {
			tr.CloseIdleConnections()
			_ = stdin.Close()
			var werr error
			timedOut := false
			select {
			case werr = <-done:
			case <-time.After(feedProcStopTO):
				timedOut = true
				cancel()
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				select {
				case <-done:
				case <-time.After(feedProcStopTO):
				}
			}
			cancel()
			switch {
			case timedOut:
				t.Error("feed process did not stop in time")
			case werr != nil:
				t.Error("feed process did not exit cleanly")
			case extra.count() != 0 || stderr.count() != 0:
				t.Error("feed process produced unexpected output")
			}
		})
	}
	t.Cleanup(stop)

	fetch := func(prefix string) (int, string, http.Header) {
		rctx, rcancel := context.WithTimeout(ctx, feedProcReqTO)
		defer rcancel()
		req, err := http.NewRequestWithContext(rctx, http.MethodGet, "https://"+addr+prefix+catDirSeg, nil)
		if err != nil {
			t.Fatal("feed process request could not be built")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal("feed process TLS request failed")
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		if err != nil {
			t.Fatal("feed process response read failed")
		}
		if resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 || len(resp.TLS.VerifiedChains) == 0 {
			t.Fatal("feed process response was not over verified TLS 1.3")
		}
		return resp.StatusCode, string(b), resp.Header
	}

	check := func(prefix string, want int, wantBody string) {
		t.Helper()
		code, b, h := fetch(prefix)
		switch want {
		case http.StatusOK:
			if code != http.StatusOK || userinfo == nil {
				t.Fatal("feed process success response was unexpected")
			}
			wantInfo := userinfo()
			if wantInfo == "" {
				t.Fatal("feed process expected userinfo was empty")
			}
			if b != wantBody ||
				!slices.Equal(h.Values("Subscription-Userinfo"), []string{wantInfo}) ||
				len(h.Values("Cache-Control")) != 1 || h.Get("Cache-Control") != "no-store, private" ||
				len(h.Values("Vary")) != 1 || h.Get("Vary") != "User-Agent" ||
				h.Get("Content-Type") != "text/plain; charset=utf-8" || len(h.Values("Location")) != 0 {
				t.Fatal("feed process success response was unexpected")
			}
		case http.StatusUnauthorized, http.StatusServiceUnavailable:
			fixed := feedProcDenied
			if want == http.StatusServiceUnavailable {
				fixed = feedProcUnavail
			}
			if code != want || b != fixed || h.Get("Content-Type") != "application/json" ||
				h.Get("Cache-Control") != "no-store, private" || len(h.Values("Subscription-Userinfo")) != 0 ||
				len(h.Values("Location")) != 0 {
				t.Fatal("feed process denial response was unexpected")
			}
			all := b
			for k, v := range h {
				all += k + strings.Join(v, "")
			}
			for _, s := range []string{sub, catDirSeg, catDirProbe, hex.EncodeToString(sealKey), string(catDirKey()), hex.EncodeToString(catDirKey()), "vless://"} {
				if s != "" && strings.Contains(all, s) {
					t.Fatal("feed process denial exposed protected data")
				}
			}
		default:
			t.Fatal("unsupported feed process expectation")
		}
	}
	list = func(want int, body string) {
		t.Helper()
		check("/sub/", want, body)
	}
	config = func(want int, jsonBody string) {
		t.Helper()
		check("/json/", want, jsonBody)
	}
	return list, config, stop
}
