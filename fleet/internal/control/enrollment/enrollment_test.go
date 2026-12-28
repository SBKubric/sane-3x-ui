package enrollment

import (
	"bytes"
	"context"
	"log"
	"testing"
	"time"
)

const (
	nodeA = "c7000000-0000-4000-8000-000000000014"
	nodeB = "c7000000-0000-4000-8000-000000000015"
	incA  = "c7000000-0000-4000-8000-000000000016"
	incB  = "c7000000-0000-4000-8000-000000000017"
)

func setup(t *testing.T) (*Service, *memoryRepo, *time.Time, EnrollmentEvidence) {
	t.Helper()
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	repo := &memoryRepo{
		invites: map[string]Invite{
			"row-a": {NodeID: nodeA, ExpiresAt: now.Add(time.Minute)},
			"row-b": {NodeID: nodeB, ExpiresAt: now.Add(time.Minute)},
		},
		nodes: make(map[string]NodeRecord),
	}
	e := EnrollmentEvidence{
		TLS:   TLSEvidence{Attempt: "attempt-a", VerifiedServer: true},
		CSR:   CSREvidence{Attempt: "attempt-a", Verified: true, Identity: Identity{NodeID: nodeA, Fingerprint: "fingerprint-a", Incarnation: incA, Generation: "7"}},
		Proof: InviteEvidence{Attempt: "attempt-a", InviteID: "row-a", Verified: true},
	}
	return New(repo, func() time.Time { return now }), repo, &now, e
}

func TestEnrollConsumesInviteAndRecordsPendingIdentity(t *testing.T) {
	svc, repo, _, e := setup(t)
	got, err := svc.Enroll(context.Background(), nodeA, e)
	want := State{NodeID: nodeA, Status: PendingApproval, Revision: 1}
	if err != nil || got != want {
		t.Fatalf("enroll = %+v, %v; want %+v", got, err, want)
	}
	if !repo.invites["row-a"].Consumed || repo.invites["row-b"].Consumed || len(repo.nodes) != 1 {
		t.Fatal("enrollment did not commit exactly the intended invite and node")
	}
	n := repo.nodes[nodeA]
	if n.State != want || n.Enrolled != e.CSR.Identity || n.Current != e.CSR.Identity || !n.Active {
		t.Fatal("pending row lost the verified identity or has unexpected state")
	}
}

func TestEnrollmentAndDenialsDoNotLogEvidenceOrAdapterDiagnostics(t *testing.T) {
	var logged bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(writer) })

	svc, repo, _, e := setup(t)
	ctx := context.Background()
	repo.fault = "commit"
	if got, err := svc.Enroll(ctx, nodeA, e); got != (State{}) || err != ErrUnavailable {
		t.Fatal("adapter error was not redacted")
	}
	repo.fault = ""
	if _, err := svc.Enroll(ctx, nodeA, e); err != nil {
		t.Fatal("test enrollment did not succeed after rollback")
	}
	if got, err := svc.Enroll(ctx, nodeA, e); got != (State{}) || err != ErrUnauthenticated {
		t.Fatal("replay returned unexpected data")
	}
	if logged.Len() != 0 {
		t.Fatal("enrollment wrote to the standard logger")
	}
}
