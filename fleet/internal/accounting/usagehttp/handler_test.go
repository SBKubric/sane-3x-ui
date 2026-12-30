package usagehttp_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagehttp"
)

const (
	path         = "/agent/v1/usage/batch"
	incarnation  = "ce000000-0000-4000-8000-000000000006"
	subscription = "ce000000-0000-4000-8000-000000000002"
	body         = `{"agentIncarnation":"` + incarnation + `","firstSeq":"1","events":[{"seq":"1","subscriptionId":"` + subscription + `","localCredentialId":"alias","quotaEpoch":"9","upBytes":"7","downBytes":"3","observedAt":"2026-12-24T11:00:00.123456789Z"}]}`
)

func scope() pgstore.UsageScope {
	return pgstore.UsageScope{
		Issuer:   accounting.Issuer{Chain: "ce000000-0000-4000-8000-000000000004", Node: "ce000000-0000-4000-8000-000000000005", Assignment: "ce000000-0000-4000-8000-000000000008", Generation: 13, Incarnation: incarnation},
		Bindings: map[string]pgstore.UsageBinding{"alias": {Subscription: subscription, Epochs: []uint64{9}, UnlimitedEpochs: []uint64{9}}},
	}
}

func request() *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	leaf := &x509.Certificate{Raw: []byte("verified"), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	return r
}

type storeFunc func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error)

func (f storeFunc) ApplyUsage(ctx context.Context, s pgstore.UsageScope, b accounting.Batch) (uint64, error) {
	return f(ctx, s, b)
}

func TestFencedCumulativeAck(t *testing.T) {
	r := request()
	var order []string
	resolve := func(ctx context.Context, leaf *x509.Certificate) (usagehttp.Acquire, error) {
		if leaf != r.TLS.VerifiedChains[0][0] {
			t.Fatal("wrong leaf")
		}
		order = append(order, "resolve")
		return func(context.Context) (usagehttp.Fence, error) {
			order = append(order, "acquire")
			return usagehttp.Fence{Scope: scope(), Verify: func(_ context.Context, b accounting.Batch) error {
				if len(b.Events) != 1 || b.Events[0].ObservedAt.Nanosecond() != 123456789 {
					t.Fatal("sample not passed intact")
				}
				order = append(order, "verify")
				return nil
			}, Release: func() error { order = append(order, "release"); return nil }}, nil
		}, nil
	}
	store := storeFunc(func(ctx context.Context, s pgstore.UsageScope, b accounting.Batch) (uint64, error) {
		order = append(order, "commit")
		if !reflect.DeepEqual(s, scope()) || b.Incarnation != incarnation || b.FirstSeq != 1 || len(b.Events) != 1 || b.Events[0].Up != 7 || b.Events[0].Down != 3 {
			t.Fatal("unexpected scope or batch")
		}
		return 9007199254740993, nil
	})
	w := httptest.NewRecorder()
	usagehttp.New(store, resolve).ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != `{"ackSeq":"9007199254740993","agentIncarnation":"`+incarnation+`"}` || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" || !reflect.DeepEqual(order, []string{"resolve", "acquire", "verify", "commit", "release"}) {
		t.Fatalf("got %d %q, order %v", w.Code, w.Body, order)
	}
}
