package delivery

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/managed/usage"
)

func refused(t *testing.T, ctx context.Context, store *usage.Store, i usage.Issuer, cfg Config, want error) {
	t.Helper()
	if got, err := Step(ctx, store, i, cfg); got != (usage.Ack{}) || !errors.Is(err, want) {
		t.Fatalf("receipt=%v err=%v; want no ACK and %v", got, err, want)
	}
}

func TestRejectBeforeAuthority(t *testing.T) {
	_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	seed(t, s, 1, "alias")
	base := fixture(t, tls.RequireAndVerifyClientCert, func(http.ResponseWriter, *http.Request) { t.Error("unexpected HTTP") })
	base.Acquire = func(context.Context, string, [32]byte, usage.Issuer) (time.Time, func(), error) {
		t.Error("acquired for invalid input")
		return time.Time{}, nil, ErrAuthority
	}
	for _, origin := range []string{
		"http://127.0.0.1", base.Origin + "/", base.Origin + "?", base.Origin + "#", base.Origin + "?bad=1",
		"https://user@127.0.0.1", "https://127.0.0.1:", "https://127.0.0.1:0", "https://127.0.0.1:65536",
		"https://[127.0.0.1]", "https://[::1%25lo]", "https://::1", "https://a:b:123", "https://a,b",
	} {
		t.Run(origin, func(t *testing.T) {
			cfg := base
			cfg.Origin = origin
			refused(t, t.Context(), s, issuer, cfg, ErrConfig)
		})
	}
	for name, change := range map[string]func(*Config){
		"missing-roots":    func(cfg *Config) { cfg.Roots = nil },
		"empty-roots":      func(cfg *Config) { cfg.Roots = x509.NewCertPool() },
		"missing-identity": func(cfg *Config) { cfg.Certificate = tls.Certificate{} },
		"wrong-eku": func(cfg *Config) {
			cfg.Certificate = certificate(t, x509.ExtKeyUsageServerAuth, time.Now().Add(time.Hour))
		},
		"expired":       func(cfg *Config) { cfg.Certificate = certificate(t, x509.ExtKeyUsageClientAuth, time.Now()) },
		"truncated-key": func(cfg *Config) { cfg.Certificate.PrivateKey = ed25519.PrivateKey{} },
		"wrong-key":     func(cfg *Config) { cfg.Certificate.PrivateKey = clientCert(t).PrivateKey },
		"no-guard":      func(cfg *Config) { cfg.Acquire = nil },
		"zero-limit":    func(cfg *Config) { cfg.Limit = 0 },
		"huge-limit":    func(cfg *Config) { cfg.Limit = 1 << 30 },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			change(&cfg)
			refused(t, t.Context(), s, issuer, cfg, ErrConfig)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	refused(t, ctx, s, issuer, base, context.Canceled)
	cursors(t, s, 1, 1)
}

func TestRejectMissingMutualTLSOrAuthority(t *testing.T) {
	_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	seed(t, s, 1, "alias")
	deny := func(http.ResponseWriter, *http.Request) { t.Error("payload reached HTTP") }
	base := fixture(t, tls.RequireAndVerifyClientCert, deny)
	refused(t, t.Context(), s, issuer, fixture(t, tls.NoClientCert, deny), ErrTransport)
	cfg := base
	cfg.Roots = x509.NewCertPool()
	cfg.Roots.AddCert(clientCert(t).Leaf)
	refused(t, t.Context(), s, issuer, cfg, ErrTransport)
	cfg = base
	cfg.Certificate = clientCert(t)
	cfg.Certificate.Leaf = base.Certificate.Leaf // misleading cache
	refused(t, t.Context(), s, issuer, cfg, ErrAuthority)
	cfg.Acquire = func(context.Context, string, [32]byte, usage.Issuer) (time.Time, func(), error) {
		return time.Now().Add(time.Minute), func() {}, nil
	}
	refused(t, t.Context(), s, issuer, cfg, ErrTransport) // server denies the actual leaf
	other := issuer
	other.Generation++
	refused(t, t.Context(), s, other, base, ErrAuthority)
	released := false
	cfg = base
	cfg.Acquire = func(context.Context, string, [32]byte, usage.Issuer) (time.Time, func(), error) {
		return time.Now(), func() { released = true }, nil
	}
	refused(t, t.Context(), s, issuer, cfg, ErrAuthority)
	if !released {
		t.Error("expired guard was not released")
	}
	cursors(t, s, 1, 1)
	if err := s.Fence(t.Context(), issuer); err != nil {
		t.Fatal(err)
	}
	refused(t, t.Context(), s, issuer, base, ErrStore)
}

func TestResponseStallHonorsCancellation(t *testing.T) {
	_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	seed(t, s, 1, "alias")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var entered atomic.Bool
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		entered.Store(true)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("connection not closed")
		}
	})
	refused(t, ctx, s, issuer, cfg, context.Canceled)
	if !entered.Load() {
		t.Fatal("HTTP not reached")
	}
	cursors(t, s, 1, 1)
}

func TestRequestBounds(t *testing.T) {
	for _, alias := range []string{strings.Repeat("a", 1<<20), strings.Repeat("<", 1<<18)} {
		_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
		seed(t, s, 1, alias)
		cfg := fixture(t, tls.RequireAndVerifyClientCert, func(http.ResponseWriter, *http.Request) { t.Error("oversized HTTP") })
		refused(t, t.Context(), s, issuer, cfg, ErrBatch)
		cursors(t, s, 1, 1)
	}
}

func TestLeaseExpiresBeforeResponseCompletes(t *testing.T) {
	_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
	seed(t, s, 1, "alias")
	var entered atomic.Bool
	cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		entered.Store(true)
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("server outlived lease")
		}
	})
	acquire := cfg.Acquire
	cfg.Acquire = func(ctx context.Context, origin string, fp [32]byte, i usage.Issuer) (time.Time, func(), error) {
		_, release, err := acquire(ctx, origin, fp, i)
		return time.Now().Add(time.Second), release, err
	}
	refused(t, t.Context(), s, issuer, cfg, context.DeadlineExceeded)
	if !entered.Load() {
		t.Fatal("HTTP not reached")
	}
	cursors(t, s, 1, 0)
}

func TestResponseSizeBoundaryAndLateTrailer(t *testing.T) {
	for _, late := range []bool{false, true} {
		_, s := open(t, filepath.Join(t.TempDir(), "usage.db"))
		seed(t, s, 1, "alias")
		cfg := fixture(t, tls.RequireAndVerifyClientCert, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.(http.Flusher).Flush()
			body := receipt("1")
			_, _ = io.WriteString(w, body+strings.Repeat(" ", 4096-len(body)))
			if late {
				w.Header().Set(http.TrailerPrefix+"Content-Encoding", "gzip")
			}
		})
		if late {
			refused(t, t.Context(), s, issuer, cfg, ErrReceipt)
			cursors(t, s, 1, 0)
		} else {
			if ack, err := Step(t.Context(), s, issuer, cfg); err != nil || ack.Seq != "1" {
				t.Fatalf("exact size: %v, %v", ack, err)
			}
			cursors(t, s, 0, 0)
		}
	}
}
func TestHTTPSOriginForms(t *testing.T) {
	for _, origin := range []string{"https://cp.example.invalid", "https://cp-1.example.invalid:8443", "https://[::1]:443", "https://127.0.0.1"} {
		if !validOrigin(origin) {
			t.Errorf("rejected valid origin %s", origin)
		}
	}
}
