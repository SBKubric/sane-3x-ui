package accounting

import (
	"errors"
	"sync"
	"testing"
	"time"
)

var (
	start = time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	realA = Issuer{Chain: "A", Node: "a", Assignment: "A1", Generation: 1, Incarnation: "inc-A1"}
	realB = Issuer{Chain: "B", Node: "b", Assignment: "B1", Generation: 1, Incarnation: "inc-B1"}
)

func requireError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func fixture(t *testing.T, quota Quota) *Escrow {
	t.Helper()
	s := NewEscrow()
	requireError(t, s.SetPolicy(Policy{Subscription: "sub", Epoch: 1, Quota: quota, AllowClaims: true}), nil)
	for _, real := range []Issuer{realA, realB} {
		requireError(t, s.InstallReal(real), nil)
		requireError(t, s.Bind(real, "local", "sub", 1), nil)
	}
	return s
}

func ask(key string, n uint64) ClaimRequest {
	return ClaimRequest{Subscription: "sub", Epoch: 1, Key: key, Desired: n}
}

func claim(t *testing.T, s *Escrow, real Issuer, key string, n uint64) ClaimResult {
	t.Helper()
	r, err := s.Claim(real, ask(key, n), start)
	requireError(t, err, nil)
	return r
}

func ledger(t *testing.T, s *Escrow, epoch, spent, reserved, quarantine, available uint64) {
	t.Helper()
	got, err := s.Balance("sub", epoch)
	requireError(t, err, nil)
	if got.Quota.Unlimited || got.Spent != spent || got.Reserved != reserved || got.Quarantined != quarantine || got.Available == nil || *got.Available != available || spent+reserved+quarantine+available != got.Quota.Bytes {
		t.Fatalf("balance = %+v, want spent=%d reserved=%d quarantine=%d available=%d", got, spent, reserved, quarantine, available)
	}
}

func TestCompetingClaimsSerializeCommonQuota(t *testing.T) {
	for _, first := range []Issuer{realA, realB, {}} {
		name := first.Chain
		if name == "" {
			name = "concurrent"
		}
		t.Run(name, func(t *testing.T) {
			s := fixture(t, Quota{Bytes: 10})
			var results [2]ClaimResult
			var errs [2]error
			reals := [2]Issuer{realA, realB}
			invoke := func(i int) { results[i], errs[i] = s.Claim(reals[i], ask("same-key", 10), start) }
			switch first {
			case realA:
				invoke(0)
				invoke(1)
			case realB:
				invoke(1)
				invoke(0)
			default:
				var wg sync.WaitGroup
				ready := make(chan struct{}, 2)
				goNow := make(chan struct{})
				for i := range reals {
					wg.Add(1)
					go func(i int) { defer wg.Done(); ready <- struct{}{}; <-goNow; invoke(i) }(i)
				}
				<-ready
				<-ready
				close(goNow)
				wg.Wait()
			}
			var grants, pending int
			for i, r := range results {
				requireError(t, errs[i], nil)
				if r.Pending {
					pending++
					if r.Grant != (Receipt{}) || reals[i] == first {
						t.Fatalf("pending result leaked a grant or won out of order: %+v", r)
					}
				} else {
					grants++
					if r.Grant.Issuer != reals[i] || r.Grant.Amount != 10 || r.Grant.ID == "" {
						t.Fatalf("wrong issued authority: %+v", r)
					}
				}
			}
			if grants != 1 || pending != 1 {
				t.Fatalf("grants=%d pending=%d", grants, pending)
			}
			ledger(t, s, 1, 0, 10, 0, 0)
		})
	}
}

func TestClaimReplayKeepsOriginalReceipt(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	original := claim(t, s, realA, "key", 10)
	again, err := s.Claim(realA, ask("key", 10), start.Add(5*time.Minute))
	requireError(t, err, nil)
	if original != again || !original.Grant.NotAfter.Equal(start.Add(time.Hour)) {
		t.Fatalf("receipt changed: %+v -> %+v", original, again)
	}
	_, err = s.Claim(realA, ask("key", 9), start)
	requireError(t, err, ErrIdempotency)
	_, err = s.Claim(realA, ask("key", 0), start)
	requireError(t, err, ErrInvalid)
	ledger(t, s, 1, 0, 10, 0, 0)
}

func TestClaimChecksBoundSubscriptionBeforeStaleIssuerOrReplay(t *testing.T) {
	s := fixture(t, Quota{Bytes: 10})
	requireError(t, s.SetPolicy(Policy{Subscription: "other", Epoch: 1, Quota: Quota{Bytes: 10}, AllowClaims: true}), nil)
	requireError(t, s.Bind(realB, "other-local", "other", 1), nil)
	claim(t, s, realA, "cached", 5)
	requireError(t, s.RetireReal(realA), nil)

	for _, tc := range []struct {
		name, subscription, key string
		want                    error
	}{
		{"own_fresh", "sub", "fresh", ErrStale},
		{"own_cached", "sub", "cached", ErrStale},
		{"foreign_fresh", "other", "fresh", ErrScope},
		{"foreign_cached_key", "other", "cached", ErrScope},
		{"missing_cached_key", "missing", "cached", ErrScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := s.Claim(realA, ClaimRequest{Subscription: tc.subscription, Epoch: 1, Key: tc.key, Desired: 5}, start)
			requireError(t, err, tc.want)
			if r != (ClaimResult{}) {
				t.Fatalf("rejected claim returned a result: %+v", r)
			}
		})
	}
	wrongFence := realA
	wrongFence.Generation++ // Merely knowing the retired incarnation is not a subscription binding.
	_, err := s.Claim(wrongFence, ask("cached", 5), start)
	requireError(t, err, ErrScope)
	ledger(t, s, 1, 0, 0, 5, 5)
}
