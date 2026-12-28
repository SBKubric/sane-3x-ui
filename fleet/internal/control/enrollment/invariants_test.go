package enrollment

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"sync"
	"testing"
	"time"
)

func TestSingleUseInviteHasOneWinner(t *testing.T) {
	svc, repo, _, e := setup(t)
	const contenders = 32
	type result struct {
		s State
		i Identity
		e error
	}
	ready := sync.WaitGroup{}
	ready.Add(contenders)
	start := make(chan struct{})
	results := make(chan result, contenders)
	for j := range contenders {
		go func() {
			attempt := e
			if j%2 != 0 {
				attempt.CSR.Identity.Fingerprint = "fingerprint-b"
				attempt.TLS.Attempt = "attempt-b"
				attempt.CSR.Attempt = "attempt-b"
				attempt.Proof.Attempt = "attempt-b"
			}
			ready.Done()
			<-start
			s, err := svc.Enroll(context.Background(), nodeA, attempt)
			results <- result{s, attempt.CSR.Identity, err}
		}()
	}
	ready.Wait()
	close(start)
	winners := 0
	var winner Identity
	for range contenders {
		x := <-results
		switch x.e {
		case nil:
			winners++
			winner = x.i
			if x.s != (State{NodeID: nodeA, Status: PendingApproval, Revision: 1}) {
				t.Errorf("unexpected successful result: %+v", x.s)
			}
		case ErrUnauthenticated:
			if x.s != (State{}) {
				t.Errorf("unsuccessful contender received a result: %+v", x.s)
			}
		default:
			t.Errorf("unexpected loser error: %v", x.e)
		}
	}
	if winners != 1 || len(repo.nodes) != 1 || repo.nodes[nodeA].Enrolled != winner || !repo.invites["row-a"].Consumed || repo.invites["row-b"].Consumed {
		t.Fatalf("got %d winners; persisted result must match exactly one winner", winners)
	}
}

func TestInviteExpiryIsAnExclusiveBoundary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delta time.Duration
		want  error
	}{
		{"last nanosecond", -time.Nanosecond, nil},
		{"exact expiry", 0, ErrUnauthenticated},
		{"first nanosecond after", time.Nanosecond, ErrUnauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, now, e := setup(t)
			*now = repo.invites["row-a"].ExpiresAt.Add(tc.delta)
			got, err := svc.Enroll(context.Background(), nodeA, e)
			if err != tc.want || repo.invites["row-a"].Consumed != (tc.want == nil) || (tc.want != nil && got != (State{})) {
				t.Fatalf("enroll at expiry + %s: %+v, %v; want %v", tc.delta, got, err, tc.want)
			}
			_, exists := repo.nodes[nodeA]
			if exists != (tc.want == nil) {
				t.Fatal("expiry check and node enrollment disagree")
			}
		})
	}
}

func TestEnrollRejectsMismatchedProofsOrForeignNodeWithoutConsumption(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*EnrollmentEvidence)
		want   error
	}{
		{"invalid invite proof on resolved live invite", func(e *EnrollmentEvidence) { e.Proof.Verified = false }, ErrScopeDenied},
		{"unknown invite", func(e *EnrollmentEvidence) { e.Proof.InviteID = "row-unknown" }, ErrUnauthenticated},
		{"foreign invite", func(e *EnrollmentEvidence) { e.Proof.InviteID = "row-b" }, ErrScopeDenied},
		{"unverified server tls", func(e *EnrollmentEvidence) { e.TLS.VerifiedServer = false }, ErrScopeDenied},
		{"unverified csr", func(e *EnrollmentEvidence) { e.CSR.Verified = false }, ErrScopeDenied},
		{"stale tls exchange", func(e *EnrollmentEvidence) { e.TLS.Attempt = "foreign-attempt" }, ErrScopeDenied},
		{"stale csr exchange", func(e *EnrollmentEvidence) { e.CSR.Attempt = "foreign-attempt" }, ErrScopeDenied},
		{"stale invite exchange", func(e *EnrollmentEvidence) { e.Proof.Attempt = "foreign-attempt" }, ErrScopeDenied},
		{"absent attempt correlation", func(e *EnrollmentEvidence) { e.TLS.Attempt = ""; e.CSR.Attempt = ""; e.Proof.Attempt = "" }, ErrScopeDenied},
		{"foreign csr identity", func(e *EnrollmentEvidence) { e.CSR.Identity.NodeID = nodeB }, ErrScopeDenied},
		{"unbound fingerprint", func(e *EnrollmentEvidence) { e.CSR.Identity.Fingerprint = "" }, ErrScopeDenied},
		{"unbound incarnation", func(e *EnrollmentEvidence) { e.CSR.Identity.Incarnation = "" }, ErrScopeDenied},
		{"noncanonical generation", func(e *EnrollmentEvidence) { e.CSR.Identity.Generation = "07" }, ErrScopeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, _, e := setup(t)
			tc.change(&e)
			got, err := svc.Enroll(context.Background(), nodeA, e)
			if err != tc.want || got != (State{}) || len(repo.nodes) != 0 || repo.invites["row-a"].Consumed || repo.invites["row-b"].Consumed {
				t.Fatalf("mismatched enrollment = %+v, %v; want %v and no mutation", got, err, tc.want)
			}
		})
	}
}

func TestC0InviteDenials(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/v1/fixtures/scopes.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name, Action, Authority, Denial string
		Bound                           struct {
			VerifiedServerTLS, VerifiedCSR bool
			ValidOneUseInvite              *bool
		}
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, v := range vectors {
		switch v.Name {
		case "enroll-missing-invite-proof", "enroll-invalid-one-use-invite", "expired-used-or-revoked-invite":
		default:
			continue
		}
		if seen[v.Name] || v.Action != "enroll" {
			t.Fatalf("unexpected C0 fixture: %s", v.Name)
		}
		seen[v.Name] = true
		t.Run(v.Name, func(t *testing.T) {
			if v.Authority == "invite" {
				svc, repo, _, e := setup(t)
				e.TLS.VerifiedServer = v.Bound.VerifiedServerTLS
				e.CSR.Verified = v.Bound.VerifiedCSR
				e.Proof = InviteEvidence{Attempt: e.Proof.Attempt, InviteID: e.Proof.InviteID}
				if v.Bound.ValidOneUseInvite != nil {
					e.Proof.Verified = *v.Bound.ValidOneUseInvite
				}
				assertInviteDenial(t, svc, repo, e, v.Denial)
				return
			}
			if v.Authority != "unauthenticated" {
				t.Fatalf("unexpected C0 authority %q", v.Authority)
			}
			for _, tc := range []struct {
				name   string
				change func(*Invite, *InviteEvidence, time.Time)
			}{
				{"absent", func(_ *Invite, p *InviteEvidence, _ time.Time) { *p = InviteEvidence{} }},
				{"unresolved", func(_ *Invite, p *InviteEvidence, _ time.Time) { p.InviteID = "" }},
				{"unknown", func(_ *Invite, p *InviteEvidence, _ time.Time) { p.InviteID = "row-unknown" }},
				{"expired", func(i *Invite, _ *InviteEvidence, now time.Time) { i.ExpiresAt = now }},
				{"consumed", func(i *Invite, _ *InviteEvidence, _ time.Time) { i.Consumed = true }},
				{"revoked", func(i *Invite, _ *InviteEvidence, _ time.Time) { i.Revoked = true }},
				{"foreign", func(_ *Invite, p *InviteEvidence, _ time.Time) { p.InviteID = "row-b" }},
				{"uncorrelated", func(_ *Invite, p *InviteEvidence, _ time.Time) { p.Attempt = "other-attempt" }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					svc, repo, now, e := setup(t)
					i := repo.invites["row-a"]
					e.Proof.Verified = false
					tc.change(&i, &e.Proof, *now)
					repo.invites["row-a"] = i
					assertInviteDenial(t, svc, repo, e, v.Denial)
				})
			}
		})
	}
	if len(seen) != 3 {
		t.Fatalf("found %d of 3 required C0 invite vectors", len(seen))
	}
}

func assertInviteDenial(t *testing.T, svc *Service, repo *memoryRepo, e EnrollmentEvidence, code string) {
	t.Helper()
	before := maps.Clone(repo.invites)
	got, err := svc.Enroll(context.Background(), nodeA, e)
	if err == nil || err.Error() != code || got != (State{}) || len(repo.nodes) != 0 || !maps.Equal(repo.invites, before) {
		t.Fatalf("enroll = %+v, %v; want %s, no receipt and unchanged repository", got, err, code)
	}
}

func TestEnrollmentReplayAndSecondInviteCannotReplaceIdentity(t *testing.T) {
	svc, repo, _, e := setup(t)
	ctx := context.Background()
	if _, err := svc.Enroll(ctx, nodeA, e); err != nil {
		t.Fatal(err)
	}
	before := repo.nodes[nodeA]
	for _, node := range []string{nodeA, nodeB} {
		replay := e
		replay.CSR.Identity.NodeID = node
		got, err := svc.Enroll(ctx, node, replay)
		if err != ErrUnauthenticated || got != (State{}) || repo.nodes[nodeA] != before || len(repo.nodes) != 1 {
			t.Fatalf("replay returned %+v, %v", got, err)
		}
	}
	second := repo.invites["row-a"]
	second.Consumed = false
	repo.invites["row-replacement"] = second
	e.Proof.InviteID = "row-replacement"
	e.CSR.Identity.Fingerprint = "fingerprint-b"
	got, err := svc.Enroll(ctx, nodeA, e)
	if err != ErrConflict || got != (State{}) || repo.nodes[nodeA] != before || repo.invites["row-replacement"].Consumed {
		t.Fatalf("second invite replaced existing enrollment: %+v, %v", got, err)
	}
}

func TestRevokedInviteCannotEnroll(t *testing.T) {
	svc, repo, _, e := setup(t)
	i := repo.invites["row-a"]
	i.Revoked = true
	repo.invites["row-a"] = i
	got, err := svc.Enroll(context.Background(), nodeA, e)
	if err != ErrUnauthenticated || got != (State{}) || len(repo.nodes) != 0 || repo.invites["row-a"] != i {
		t.Fatalf("revoked invite produced state: %+v, %v", got, err)
	}
}

func TestEnrollmentRollsBackOnWriteAndCommitFailures(t *testing.T) {
	for _, fault := range []string{"node-write", "commit"} {
		t.Run(fault, func(t *testing.T) {
			svc, repo, _, e := setup(t)
			ctx := context.Background()
			repo.fault = fault
			got, err := svc.Enroll(ctx, nodeA, e)
			if err != ErrUnavailable || got != (State{}) || len(repo.nodes) != 0 || repo.invites["row-a"].Consumed {
				t.Fatalf("rollback did not fail cleanly or leaked adapter details: %+v, %v", got, err)
			}
			repo.fault = ""
			if _, err := svc.Enroll(ctx, nodeA, e); err != nil {
				t.Fatalf("rolled-back invite was not reusable: %v", err)
			}
		})
	}
}
