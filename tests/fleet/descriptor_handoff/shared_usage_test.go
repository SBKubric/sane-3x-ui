//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
)

const sharedQuota = 100

func TestSharedUsageAcrossProfiles(t *testing.T) {
	j := loadJoint(t)
	escrow := accounting.NewEscrow()
	ent := &j.authority.Entitlement
	ent.QuotaBytes = strconv.Itoa(sharedQuota)
	var ce struct{ QuotaEpoch string }
	decode(t, j.fixtures.Feed.Owner.Entitlement, &ce)
	epoch, err := strconv.ParseUint(ce.QuotaEpoch, 10, 64)
	if err != nil {
		t.Fatalf("fixture quota epoch: %v", err)
	}
	sub := ent.SubscriptionID
	policy := accounting.Policy{Subscription: sub, Epoch: epoch, Quota: accounting.Quota{Bytes: sharedQuota},
		AllowClaims: ent.Enabled && len(ent.DisableReasons) == 0, ExpiresAt: ent.ExpiresAt}
	if err := escrow.SetPolicy(policy); err != nil {
		t.Fatalf("install finite owner policy: %v", err)
	}

	labels := [2]string{"A", "B"}
	var issuers [2]accounting.Issuer
	var locals [2]string
	for i, label := range labels {
		r := j.fixtures.Feed.Profiles[label]
		if r.Scope.SubscriptionID != sub {
			t.Fatalf("REAL %s is outside the finite owner subscription", label)
		}
		generation, err := strconv.ParseUint(r.Fence.AssignmentGeneration, 10, 64)
		if err != nil {
			t.Fatalf("REAL %s assignment generation: %v", label, err)
		}
		issuers[i] = accounting.Issuer{Chain: r.Scope.ChainID, Node: r.Fence.NodeID, Assignment: r.Fence.AssignmentID,
			Incarnation: r.Fence.AgentIncarnation, Generation: generation}
		locals[i] = "fixture-accounting-credential-" + label
		if err := escrow.InstallReal(issuers[i]); err != nil {
			t.Fatalf("InstallReal(%s): %v", label, err)
		}
		if err := escrow.Bind(issuers[i], locals[i], sub, epoch); err != nil {
			t.Fatalf("Bind(%s): %v", label, err)
		}
	}
	// The same subscription is finite before either E05 operation is issued.
	candidate := j.issueAndBuildCandidate(t, jointOptions{})
	for _, label := range labels {
		intent := j.agents[label].intent
		if intent.EntitlementSubscriptionID != sub || intent.QuotaBytes != "100" {
			t.Fatalf("E05 %s was not issued under the shared finite entitlement", label)
		}
	}

	checkBalance := func(stage string, spent, available uint64, held [2]uint64) {
		t.Helper()
		b, err := escrow.Balance(sub, epoch)
		if err != nil || b.Available == nil || *b.Available != available || b.Quota != policy.Quota ||
			b.Spent != spent || b.Reserved != held[0]+held[1] || b.Quarantined != 0 ||
			b.Spent+b.Reserved+b.Quarantined+*b.Available != sharedQuota {
			t.Fatalf("%s: balance %+v, error %v; want spent=%d available=%d reserved by REAL=%v", stage, b, err, spent, available, held)
		}
		wantRows := make(map[[2]string]uint64)
		for i, amount := range held {
			if amount != 0 {
				wantRows[[2]string{issuers[i].Chain, issuers[i].Node}] = amount
			}
		}
		for _, row := range b.ByReal {
			key := [2]string{row.Chain, row.Node}
			if wantRows[key] == 0 || row.Reserved != wantRows[key] || row.Quarantined != 0 {
				t.Fatalf("%s: unexpected per-REAL accounting row %+v", stage, row)
			}
			delete(wantRows, key)
		}
		if len(wantRows) != 0 {
			t.Fatalf("%s: missing per-REAL reservations: %v", stage, wantRows)
		}
	}
	checkBalance("initial finite owner", 0, 100, [2]uint64{})

	// Same mutation key and sequence may be used independently by A and B.
	claimAt := j.fixtures.Ack.IssuedAt.Add(time.Second)
	var requests [2]accounting.ClaimRequest
	var grants [2]accounting.Receipt
	for i, amount := range [2]uint64{30, 40} {
		requests[i] = accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: "cf000000-0000-4000-8000-000000000101", Desired: amount}
		got, err := escrow.Claim(issuers[i], requests[i], claimAt)
		if err != nil || got.Pending || got.Grant.ID == "" || got.Grant.Amount != amount ||
			got.Grant.Subscription != sub || got.Grant.Epoch != epoch || got.Grant.Issuer != issuers[i] {
			t.Fatalf("initial Claim(%s): %+v, %v", labels[i], got, err)
		}
		grants[i] = got.Grant
	}
	if grants[0].ID == grants[1].ID {
		t.Fatal("different REALs share a grant ID")
	}
	checkBalance("two disjoint grants", 0, 30, [2]uint64{30, 40})

	batch := func(i int, g accounting.Receipt, seq, up, down uint64, observed time.Time) accounting.Batch {
		return accounting.Batch{Incarnation: issuers[i].Incarnation, FirstSeq: seq, Events: []accounting.Event{{
			Subscription: sub, LocalCredential: locals[i], GrantID: g.ID, Seq: seq, Epoch: epoch,
			Up: up, Down: down, ObservedAt: observed,
		}}}
	}
	apply := func(i int, b accounting.Batch) {
		t.Helper()
		if ack, err := escrow.ApplyUsage(issuers[i], b); err != nil || ack != b.FirstSeq {
			t.Fatalf("ApplyUsage(%s, seq=%d): cursor %d, error %v", labels[i], b.FirstSeq, ack, err)
		}
	}
	observedA, observedB := claimAt.Add(time.Second), claimAt.Add(2*time.Second)
	foreign := batch(0, grants[1], 1, 7, 4, observedA)
	if ack, err := escrow.ApplyUsage(issuers[0], foreign); ack != 0 || !errors.Is(err, accounting.ErrScope) {
		t.Fatalf("REAL A using B's grant: want SCOPE_DENIED and no usage ACK, got %d, %v", ack, err)
	}
	checkBalance("foreign grant rejected", 0, 30, [2]uint64{30, 40})

	first := [2]accounting.Batch{batch(0, grants[0], 1, 7, 4, observedA), batch(1, grants[1], 1, 13, 5, observedB)}
	for i, b := range first {
		// Keep the issuer's own grant, epoch and first sequence; only the
		// credential belongs to the other REAL on the same subscription.
		bad := b
		event := b.Events[0]
		event.LocalCredential = locals[1-i]
		bad.Events = []accounting.Event{event}
		if ack, err := escrow.ApplyUsage(issuers[i], bad); ack != 0 || !errors.Is(err, accounting.ErrScope) {
			t.Fatalf("REAL %s using %s's credential with its own grant: want SCOPE_DENIED and no usage ACK, got %d, %v", labels[i], labels[1-i], ack, err)
		}
		checkBalance("foreign credential rejected on "+labels[i], 0, 30, [2]uint64{30, 40})
	}

	replayClaim := func(i int) {
		t.Helper()
		replay, err := escrow.Claim(issuers[i], requests[i], observedB)
		if err != nil || replay != (accounting.ClaimResult{Grant: grants[i]}) {
			t.Fatalf("Claim replay(%s) after debit did not return the original receipt: %+v, %v", labels[i], replay, err)
		}
	}
	spentAfter := [2]uint64{11, 29}
	heldAfter := [2][2]uint64{{19, 40}, {19, 22}}
	var up, down uint64
	var lastObserved time.Time
	for i, b := range first {
		// A successful differing seq=1 also proves the rejected event did
		// not commit the first cursor or occupy its replay slot.
		apply(i, b)
		checkBalance("debit "+labels[i], spentAfter[i], 30, heldAfter[i])
		// Owner-side directional input comes only from the actual first
		// committed batches, not from either replay or the CF candidate.
		for _, event := range b.Events {
			up += event.Up
			down += event.Down
			if event.ObservedAt.After(lastObserved) {
				lastObserved = event.ObservedAt
			}
		}
		apply(i, b)
		checkBalance("usage replay "+labels[i], spentAfter[i], 30, heldAfter[i])
		replayClaim(i)
		checkBalance("claim replay "+labels[i], spentAfter[i], 30, heldAfter[i])
	}
	apply(0, first[0])
	checkBalance("A usage replay after B commits", 29, 30, heldAfter[1])
	replayClaim(0)
	checkBalance("A claim replay after B commits", 29, 30, heldAfter[1])
	if up != 20 || down != 9 || up+down != 29 || !lastObserved.Equal(observedB) {
		t.Fatalf("first committed samples: got up=%d down=%d total=%d at %s; want 20/9, total=29 at %s", up, down, up+down, lastObserved, observedB)
	}

	// Both callers ask for the entire same remainder. Either may win, but
	// the other must get no grant; check allocation as well as the ledger.
	const remainder = 30
	raceAt := observedB.Add(time.Second)
	race := accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: "cf000000-0000-4000-8000-000000000102", Desired: remainder}
	type claimResponse struct {
		index  int
		result accounting.ClaimResult
		err    error
	}
	var ready sync.WaitGroup
	ready.Add(len(issuers))
	start := make(chan struct{})
	results := make(chan claimResponse, len(issuers))
	for i, issuer := range issuers {
		go func() {
			ready.Done()
			<-start
			got, err := escrow.Claim(issuer, race, raceAt)
			results <- claimResponse{i, got, err}
		}()
	}
	ready.Wait()
	close(start)
	winner := -1
	var extra accounting.Receipt
	for range issuers {
		r := <-results
		if r.err != nil {
			t.Fatalf("concurrent Claim(%s): %v", labels[r.index], r.err)
		}
		if r.result.Pending {
			if r.result.Grant != (accounting.Receipt{}) {
				t.Fatalf("pending claim returned a grant: %+v", r.result)
			}
			continue
		}
		g := r.result.Grant
		if winner != -1 || g.ID == "" || g.ID == grants[0].ID || g.ID == grants[1].ID ||
			g.Amount != remainder || g.Issuer != issuers[r.index] || g.Subscription != sub || g.Epoch != epoch {
			t.Fatalf("unexpected concurrent allocation: %+v, previous winner=%d", r.result, winner)
		}
		winner, extra = r.index, g
	}
	if winner == -1 {
		t.Fatal("neither REAL received the remaining capacity")
	}
	held := [2]uint64{19, 22}
	held[winner] += remainder
	checkBalance("one winner, one RESERVED_PENDING", 29, 0, held)

	// E07 exposes aggregate spent, not a directional UsageTotals or a CF
	// receipt. The fixture injects the independently checked first samples;
	// no owner state is inferred from the candidate, ACK, probe or pending claim.
	header := feed.Header{QuotaBytes: ent.QuotaBytes, Usage: feed.Usage{
		UpBytes: strconv.FormatUint(up, 10), DownBytes: strconv.FormatUint(down, 10), ObservedAt: lastObserved,
	}}
	publishedAt := raceAt.Add(time.Minute)
	j.authority.Receipt.AsOf = publishedAt
	j.authority.Receipt.Header = header
	candidate["asOf"] = encode(t, publishedAt)
	candidate["header"] = encode(t, map[string]any{
		"quotaBytes": header.QuotaBytes, "expiresAt": nil,
		"usage": map[string]any{"upBytes": header.Usage.UpBytes, "downBytes": header.Usage.DownBytes,
			"observedAt": header.Usage.ObservedAt, "reason": nil},
	})
	decode(t, encode(t, candidate), &j.snapshot)
	j.projectWithHeader(t, header, "A", "B")

	// Reject an unacknowledged usage change, even with both valid entries.
	matched := j.snapshot.Header
	j.snapshot.Header.Usage.UpBytes = "21"
	j.noProjection(t, "", feed.ErrUntrustedSnapshot)
	j.snapshot.Header = matched
	// Even with the correct aggregate, both directions must match the receipt.
	j.snapshot.Header.Usage.UpBytes, j.snapshot.Header.Usage.DownBytes = matched.Usage.DownBytes, matched.Usage.UpBytes
	j.noProjection(t, "", feed.ErrUntrustedSnapshot)
	j.snapshot.Header = matched

	a := j.current("A")
	invalidA := a
	invalidA.Path.Probe = nil
	j.setCurrent(invalidA)
	j.projectWithHeader(t, header, "B")
	checkBalance("invalid A does not alter shared usage", 29, 0, held)
	j.setCurrent(a)
	j.projectWithHeader(t, header, "A", "B")

	// Only now spend all reserved bytes. Even when availability was zero,
	// pending issuance still left live reservations and did not deny either.
	end := j.authority.Context.Now
	apply(0, batch(0, grants[0], 2, 19, 0, end))
	apply(1, batch(1, grants[1], 2, 0, 22, end))
	apply(winner, batch(winner, extra, 3, 0, remainder, end))
	checkBalance("confirmed exhaustion (no bytes held)", 100, 0, [2]uint64{})
	for i, label := range labels {
		fresh := race
		fresh.Key = "cf000000-0000-4000-8000-000000000103"
		if got, err := escrow.Claim(issuers[i], fresh, end); got != (accounting.ClaimResult{}) || !errors.Is(err, accounting.ErrConflict) {
			t.Fatalf("fully spent Claim(%s): want CONFLICT and no grant, got %+v, %v", label, got, err)
		}
	}

	// Fixture-only confirmed owner restriction, not a policy writer. Keep
	// the positive quota, revisions, accepted receipts, probes and last
	// acknowledged snapshot fixed to isolate the live entitlement gate.
	ent.DisableReasons = []string{"QUOTA_EXHAUSTED"}
	j.noProjection(t, "", feed.ErrScopeDenied)
	for _, label := range labels {
		agent := j.agents[label]
		rejectACK(t, agent.exported, j.descriptorEvidence(j.current(label), agent.runtime.outcome), profileack.ErrConflict)
	}
}
