package pgstore_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

func TestUsagePreflightFailsBeforeStorage(t *testing.T) {
	const (
		id = "ce000000-0000-4000-8000-000000000001"
		a  = "ce000000-0000-4000-8000-000000000002"
		b  = "ce000000-0000-4000-8000-000000000003"
	)
	for _, tc := range []struct {
		name   string
		change func(*pgstore.UsageScope, *accounting.Batch)
		want   error
	}{
		{"missing trusted issuer", func(s *pgstore.UsageScope, _ *accounting.Batch) { s.Issuer = accounting.Issuer{} }, accounting.ErrScope},
		{"malformed batch incarnation", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Incarnation = "invalid" }, accounting.ErrInvalid},
		{"different incarnation", func(_ *pgstore.UsageScope, in *accounting.Batch) { in.Incarnation = b }, accounting.ErrStale},
		{"empty batch", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events = nil }, accounting.ErrInvalid},
		{"no zero event sequence", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[0].Seq = 0 }, accounting.ErrInvalid},
		{"firstSeq mismatch", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.FirstSeq++ }, accounting.ErrConflict},
		{"gap within batch", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[1].Seq++ }, accounting.ErrConflict},
		{"suffix also needs a binding", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[1].LocalCredential = "foreign" }, accounting.ErrScope},
		{"changed subscription", func(_ *pgstore.UsageScope, in *accounting.Batch) { in.Events[0].Subscription = b }, accounting.ErrScope},
		{"unproven epoch", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[0].Epoch++ }, accounting.ErrStale},
		{"no finite grant", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[0].GrantID = "" }, accounting.ErrConflict},
		{"unlimited grant rejected", func(s *pgstore.UsageScope, _ *accounting.Batch) {
			x := s.Bindings["local"]
			x.UnlimitedEpochs = []uint64{3}
			s.Bindings["local"] = x
		}, accounting.ErrConflict},
		{"independent unlimited proof permits storage", func(s *pgstore.UsageScope, b *accounting.Batch) {
			x := s.Bindings["local"]
			x.UnlimitedEpochs = []uint64{3}
			s.Bindings["local"] = x
			b.Events[0].GrantID = ""
			b.Events[1].GrantID = ""
		}, accounting.ErrUnavailable},
		{"unlimited mode is not proof of epoch membership", func(s *pgstore.UsageScope, b *accounting.Batch) {
			x := s.Bindings["local"]
			x.UnlimitedEpochs = []uint64{4}
			s.Bindings["local"] = x
			b.Events[0].Epoch = 4
			b.Events[0].GrantID = ""
		}, accounting.ErrStale},
		{"invalid grant ID", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[0].GrantID = strings.ToUpper(id) }, accounting.ErrInvalid},
		{"invalid UTF8 binding", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[0].LocalCredential = "\xff" }, accounting.ErrInvalid},
		{"sequence range", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.FirstSeq = math.MaxInt64 + 1 }, accounting.ErrOverflow},
		{"delta sum range", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[1].Up = math.MaxInt64; b.Events[1].Down = 1 }, accounting.ErrOverflow},
		{"observation range", func(_ *pgstore.UsageScope, b *accounting.Batch) { b.Events[0].ObservedAt = time.Unix(0, -1) }, accounting.ErrOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := pgstore.UsageScope{
				Issuer: accounting.Issuer{Chain: id, Node: id, Assignment: a, Incarnation: a, Generation: 7},
				Bindings: map[string]pgstore.UsageBinding{
					"local": {Subscription: a, Epochs: []uint64{3}},
				},
			}
			e := accounting.Event{Seq: 1, Subscription: a, LocalCredential: "local", Epoch: 3, GrantID: id, Up: 1, ObservedAt: time.Unix(0, 100)}
			batch := accounting.Batch{Incarnation: a, FirstSeq: 1, Events: []accounting.Event{e, e}}
			batch.Events[1].Seq++
			tc.change(&scope, &batch)
			// No database exists: every case must fail before any storage access.
			if ack, err := pgstore.New(nil).ApplyUsage(t.Context(), scope, batch); err != tc.want || ack != 0 {
				t.Fatalf("ApplyUsage = (%d, %v); want (0, %v)", ack, err, tc.want)
			}
		})
	}
}
