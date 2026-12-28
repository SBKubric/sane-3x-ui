package heartbeat_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

const (
	path   = "/agent/v1/heartbeat"
	nodeID = "d0000000-0000-4000-8000-000000000003"
)

type repository struct {
	record enrollment.NodeRecord
	reads  int
	err    error
}

func (r *repository) Transact(_ context.Context, apply func(enrollment.Tx) error) error {
	return apply(r)
}

func (r *repository) Node(id string) (enrollment.NodeRecord, bool, error) {
	r.reads++
	return r.record, r.record.NodeID == id, r.err
}

func (*repository) Invite(string) (enrollment.Invite, bool, error) {
	panic("heartbeat must not read invites")
}

func (*repository) ConsumeInvite(string) error { panic("heartbeat must not consume invites") }
func (*repository) PutNode(enrollment.NodeRecord) error {
	panic("heartbeat must not write nodes")
}

func newFixture() (*repository, enrollment.PeerEvidence, *x509.Certificate) {
	id := enrollment.Identity{
		NodeID: nodeID, Fingerprint: "fixture fingerprint",
		Incarnation: "d0000000-0000-4000-8000-000000000004", Generation: "1",
	}
	return &repository{record: enrollment.NodeRecord{
		State:    enrollment.State{NodeID: id.NodeID, Status: enrollment.PendingApproval, Revision: 1},
		Enrolled: id, Current: id, Active: true,
	}}, enrollment.PeerEvidence{VerifiedMTLS: true, Identity: id}, &x509.Certificate{Raw: []byte("fixture verified leaf")}
}

func newRequest(body string, leaf *x509.Certificate) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "https://example.invalid"+path, strings.NewReader(body))
	r.TLS = &tls.ConnectionState{
		VerifiedChains: [][]*x509.Certificate{{leaf}},
	}
	r.Header.Set("Content-Type", "application/json")
	return r
}

func fixedPeer(peer enrollment.PeerEvidence) heartbeat.ResolvePeer {
	return func(context.Context, *x509.Certificate) (enrollment.PeerEvidence, error) { return peer, nil }
}

type chRequests struct {
	Valid   map[string]struct{ Wire string }
	Invalid []struct {
		Name, Schema, Field string
		Value               json.RawMessage
	}
}

func loadCHRequests(t *testing.T) chRequests {
	t.Helper()
	data, err := os.ReadFile("../../../contracts/v1/ch/fixtures/heartbeat-requests.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture chRequests
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Valid["PendingHeartbeatRequest"].Wire == "" || fixture.Valid["AssignedHeartbeatRequest"].Wire == "" {
		t.Fatal("CH fixture is missing its canonical requests")
	}
	return fixture
}

func TestCHNeutralHeartbeat(t *testing.T) {
	wire := loadCHRequests(t).Valid["PendingHeartbeatRequest"].Wire
	for _, status := range []enrollment.Status{enrollment.PendingApproval, enrollment.Unassigned} {
		t.Run(string(status), func(t *testing.T) {
			repo, peer, leaf := newFixture()
			repo.record.Status = status
			before := repo.record
			req := newRequest(wire, leaf)
			// Only VerifiedChains may supply the leaf, not the presented list.
			req.TLS.PeerCertificates = []*x509.Certificate{{Raw: []byte("fixture unverified leaf")}}
			req.Header.Set("Content-Type", `Application/JSON; charset="UTF-8"`)
			resolved := 0
			h := heartbeat.New(enrollment.New(repo, nil), func(ctx context.Context, cert *x509.Certificate) (enrollment.PeerEvidence, error) {
				if ctx != req.Context() || cert != leaf {
					t.Fatal("resolver did not receive request context and verified leaf")
				}
				resolved++
				return peer, nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusNoContent || w.Body.Len() != 0 || w.Header().Get("Content-Type") != "" {
				t.Fatalf("expected empty 204 without a DTO; got %d %v %q", w.Code, w.Header(), w.Body)
			}
			if w.Header().Get("Cache-Control") != "no-store" || resolved != 1 || repo.reads != 1 || repo.record != before {
				t.Fatalf("expected no-store, one resolver call, one authoritative read and no mutation")
			}
		})
	}
}
