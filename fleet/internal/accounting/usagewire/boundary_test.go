package usagewire_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagewire"
)

func TestApplyGoldenSequenceConflicts(t *testing.T) {
	body := goldenCase(t, "finite-batch-and-large-cursor").Wire
	var fixture struct {
		UsageReplay []struct {
			Name, Error, FirstSeq, SecondSeq string
		}
	}
	readGolden(t, "semantics.golden.json", &fixture)
	checked := 0
	for _, c := range fixture.UsageReplay {
		var m mutation
		switch {
		case c.FirstSeq != "":
			m.Set = map[string]json.RawMessage{"firstSeq": json.RawMessage(fmt.Sprintf("%q", c.FirstSeq))}
		case c.SecondSeq != "":
			m.At = []json.RawMessage{json.RawMessage(`"events"`), json.RawMessage(`1`)}
			m.Set = map[string]json.RawMessage{"seq": json.RawMessage(fmt.Sprintf("%q", c.SecondSeq))}
		default:
			continue // Durable history, authority and tranche checks belong to the store.
		}
		checked++
		t.Run(c.Name, func(t *testing.T) {
			if c.Error != accounting.ErrConflict.Error() {
				t.Fatalf("unexpected CE fixture outcome: %s", c.Error)
			}
			rejectWithoutStore(t, mutate(t, body, m), finiteScope(), accounting.ErrConflict)
		})
	}
	if checked != 2 {
		t.Fatalf("executed %d body continuity vectors, want 2", checked)
	}
	t.Run("repeated sequence", func(t *testing.T) {
		wire := strings.Replace(body, `"seq":"9007199254740994"`, `"seq":"9007199254740993"`, 1)
		rejectWithoutStore(t, wire, finiteScope(), accounting.ErrConflict)
	})
	t.Run("cannot wrap MaxUint64", func(t *testing.T) {
		wire := strings.NewReplacer("9007199254740993", "18446744073709551615", "9007199254740994", "1").Replace(body)
		rejectWithoutStore(t, wire, finiteScope(), accounting.ErrConflict)
	})
}

func TestApplyStrictJSON(t *testing.T) {
	body := goldenCase(t, "finite-batch-and-large-cursor").Wire
	for _, c := range []struct{ name, from, to string }{
		{"case-sensitive envelope", `"firstSeq"`, `"FirstSeq"`},
		{"case-sensitive event", `"downBytes"`, `"DownBytes"`},
		{"repeated envelope key", `"firstSeq":`, `"firstSeq":"9007199254740993","firstSeq":`},
		{"escaped repeated envelope key", `"firstSeq":`, `"first\u0053eq":"9007199254740993","firstSeq":`},
		{"escaped repeated event key", `"upBytes":`, `"upBytes":"7","\u0075pBytes":`},
		{"second event has unknown field", `"downBytes":"0"`, `"downBytes":"0","FIXTURE_REDACTED":"FIXTURE_REDACTED"`},
		{"null event", `,"upBytes":"7"}`, `,"upBytes":"7"},null`},
		{"empty local ID", `"localCredentialId":"11"`, `"localCredentialId":""`},
		{"invalid UTF-8", `"localCredentialId":"11"`, "\"localCredentialId\":\"\xff\""},
		{"unpaired high surrogate", `"localCredentialId":"11"`, `"localCredentialId":"\ud800x"`},
		{"unpaired low surrogate", `"localCredentialId":"11"`, `"localCredentialId":"\udc00"`},
		{"empty grant", `"grantId":"` + grant + `"`, `"grantId":""`},
		{"uppercase UUID", subscription, strings.ToUpper(subscription)},
		{"nil UUID", subscription, "00000000-0000-0000-0000-000000000000"},
		{"UUID version", grant, "ce000000-0000-9000-8000-000000000007"},
		{"UUID variant", grant, "ce000000-0000-4000-c000-000000000007"},
		{"calendar", "2026-12-24T11:00:00Z", "2026-02-29T11:00:00Z"},
		{"year zero", "2026-12-24T11:00:00Z", "0000-12-24T11:00:00Z"},
		{"offset", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00+00:00"},
		{"lowercase time", "2026-12-24T11:00:00Z", "2026-12-24t11:00:00z"},
		{"leap second", "2026-12-24T11:00:00Z", "2026-12-24T11:00:60Z"},
		{"comma fraction", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00,1Z"},
		{"too many fractional digits", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00.0000000001Z"},
		{"leading zero", `"upBytes":"7"`, `"upBytes":"07"`},
		{"negative delta", `"upBytes":"7"`, `"upBytes":"-7"`},
		{"plus in decimal", `"upBytes":"7"`, `"upBytes":"+7"`},
		{"exponent in decimal", `"upBytes":"7"`, `"upBytes":"7e0"`},
		{"space in decimal", `"upBytes":"7"`, `"upBytes":"7 "`},
		{"null epoch", `"quotaEpoch":"9"`, `"quotaEpoch":null`},
	} {
		t.Run(c.name, func(t *testing.T) {
			wire := strings.Replace(body, c.from, c.to, 1)
			if wire == body {
				t.Fatal("mutation did not alter fixture")
			}
			rejectWithoutStore(t, wire, finiteScope(), accounting.ErrInvalid)
		})
	}
	for _, c := range []struct{ name, wire string }{
		{"top-level null", "null"}, {"top-level array", "[]"}, {"missing object members", "{}"},
		{"missing events array", mutate(t, body, mutation{Remove: []string{"events"}})},
		{"null events", mutate(t, body, mutation{Set: map[string]json.RawMessage{"events": json.RawMessage(`null`)}})},
		{"truncated", body[:len(body)-1]}, {"trailing object", body + "{}"}, {"trailing garbage", body + " xyz"},
		{"BOM", "\ufeff" + body},
	} {
		t.Run(c.name, func(t *testing.T) { rejectWithoutStore(t, c.wire, finiteScope(), accounting.ErrInvalid) })
	}
}

func TestApplyExactSenderProjection(t *testing.T) {
	// Shape and order emitted by json.Marshal of managed/usage.Batch from the
	// sender's unsigned ordering control: no private issuer/selection fields,
	// omitted grant, decimal strings, and time.Time marshaled in UTC.
	wire := `{"agentIncarnation":"` + incarnation + `","firstSeq":"18446744073709551614","events":[` +
		`{"seq":"18446744073709551614","subscriptionId":"` + subscription + `","localCredentialId":"😀�\\ud800\u003c","quotaEpoch":"0","upBytes":"18446744073709551615","downBytes":"0","observedAt":"2026-12-24T11:00:00.123456789Z"},` +
		`{"seq":"18446744073709551615","subscriptionId":"` + subscription + `","localCredentialId":"11","quotaEpoch":"0","upBytes":"0","downBytes":"0","observedAt":"2026-12-24T11:00:00.000000001Z"}]}`
	// An escaped member name on its own is equivalent to the literal spelling.
	escaped := strings.NewReplacer(`"quotaEpoch"`, `"quota\u0045poch"`, "😀", `\uD83D\uDE00`).Replace(wire)
	for _, c := range []struct{ name, body string }{{"sender shape", wire}, {"equivalent Unicode escapes", "	\n" + escaped + "\r "}} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			store := storeFunc(func(_ context.Context, _ pgstore.UsageScope, b accounting.Batch) (uint64, error) {
				calls++
				if b.FirstSeq != math.MaxUint64-1 || len(b.Events) != 2 || b.Events[0].Seq != math.MaxUint64-1 ||
					b.Events[1].Seq != math.MaxUint64 || b.Events[0].Up != math.MaxUint64 || b.Events[0].Epoch != 0 ||
					b.Events[0].GrantID != "" || b.Events[0].LocalCredential != `😀�\ud800<` ||
					b.Events[0].ObservedAt.Nanosecond() != 123456789 || b.Events[1].ObservedAt.Nanosecond() != 1 {
					t.Fatalf("inexact projection: %+v", b)
				}
				// The production pgstore's signed range is narrower than wire uint64.
				return 0, accounting.ErrOverflow
			})
			ack, err := usagewire.Apply(t.Context(), store, finiteScope(), []byte(c.body))
			if ack != nil || err != accounting.ErrOverflow || calls != 1 {
				t.Fatalf("got ACK present=%t, err=%v, calls=%d", ack != nil, err, calls)
			}
		})
	}
}

func TestApplyCumulativeReplayAndNoInternalRetry(t *testing.T) {
	// After the ACK is lost, the caller retransmits the same prefix; the
	// durable cursor can already be ahead of the only event in that prefix.
	event := goldenCase(t, "usage-at-client-boundary").Wire
	wire := `{"agentIncarnation":"` + incarnation + `","firstSeq":"9007199254740993","events":[` + event + `]}`
	scope := finiteScope()
	scope.Bindings["11"] = pgstore.UsageBinding{Subscription: subscription, Epochs: []uint64{9}, UnlimitedEpochs: []uint64{9}}
	calls := 0
	store := storeFunc(func(_ context.Context, _ pgstore.UsageScope, b accounting.Batch) (uint64, error) {
		calls++
		if len(b.Events) != 1 || b.Events[0].Seq != firstSeq || b.Events[0].GrantID != "" {
			t.Fatalf("wrong submitted prefix: %+v", b)
		}
		if calls == 1 {
			return firstSeq + 1, fmt.Errorf("FIXTURE_REDACTED: %w", context.DeadlineExceeded)
		}
		return firstSeq + 1, nil
	})
	ack, err := usagewire.Apply(t.Context(), store, scope, []byte(wire))
	if ack != nil || err != context.DeadlineExceeded || calls != 1 {
		t.Fatalf("first call: ACK present=%t, safe deadline=%t, calls=%d", ack != nil, err == context.DeadlineExceeded, calls)
	}
	want := goldenCase(t, "durable-usage-ack").Wire
	ack, err = usagewire.Apply(t.Context(), store, scope, []byte(wire))
	if string(ack) != want || err != nil || calls != 2 {
		t.Fatalf("external replay: got (%s, %v), cumulative ACK=%s, calls=%d", ack, err, want, calls)
	}
}

func TestApplyFailsClosedOnStoreResult(t *testing.T) {
	body := goldenCase(t, "finite-batch-and-large-cursor").Wire
	var empty struct {
		AckSeq uint64 `json:"ackSeq,string"`
	}
	if err := json.Unmarshal([]byte(goldenCase(t, "cursor-zero-no-events").Wire), &empty); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		seq  uint64
		err  error
		want error
	}{
		{"empty cursor", empty.AckSeq, nil, accounting.ErrUnavailable},
		{"behind last event", firstSeq, nil, accounting.ErrUnavailable},
		{"scope denied", firstSeq + 1, accounting.ErrScope, accounting.ErrScope},
		{"stale", firstSeq + 1, accounting.ErrStale, accounting.ErrStale},
		{"conflict", firstSeq + 1, accounting.ErrConflict, accounting.ErrConflict},
		{"canceled", firstSeq + 1, context.Canceled, context.Canceled},
		{"overflow stays distinguishable", firstSeq + 1, fmt.Errorf("FIXTURE_REDACTED: %w", accounting.ErrOverflow), accounting.ErrOverflow},
		{"unknown store result", firstSeq + 1, errors.New("FIXTURE_REDACTED"), accounting.ErrUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			store := storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) {
				calls++
				return c.seq, c.err
			})
			ack, err := usagewire.Apply(t.Context(), store, finiteScope(), []byte(body))
			if ack != nil || err != c.want || calls != 1 {
				t.Fatalf("ACK present=%t, safe error=%t, calls=%d; want nil, %v, 1", ack != nil, err == c.want, calls, c.want)
			}
		})
	}
}

func TestApplyRejectsStaleIncarnationWithoutStore(t *testing.T) {
	body := goldenCase(t, "finite-batch-and-large-cursor").Wire
	scope := finiteScope()
	other := strings.Replace(body, incarnation, "ce000000-0000-4000-8000-000000000090", 1)
	rejectWithoutStore(t, other, scope, accounting.ErrStale)
	scope.Issuer.Incarnation = "FIXTURE_REDACTED"
	rejectWithoutStore(t, body, scope, accounting.ErrScope)
}

func TestApplySeparatesSyntaxAndRange(t *testing.T) {
	body := goldenCase(t, "finite-batch-and-large-cursor").Wire
	wire := strings.Replace(body, `"upBytes":"7"`, `"upBytes":"18446744073709551616"`, 1)
	rejectWithoutStore(t, wire, finiteScope(), accounting.ErrOverflow)
	malformed := strings.Replace(wire, `"upBytes":"0"`, `"upBytes":"00"`, 1)
	rejectWithoutStore(t, malformed, finiteScope(), accounting.ErrInvalid)
}

func TestApplyPreservesPgstoreValidationOffline(t *testing.T) {
	finite := goldenCase(t, "finite-batch-and-large-cursor").Wire
	noGrant := strings.ReplaceAll(finite, `"grantId":"`+grant+`",`, "")
	large := strings.Replace(finite, `"upBytes":"7"`, `"upBytes":"9223372036854775808"`, 1)
	preEpoch := strings.Replace(finite, "2026-12-24T11:00:00Z", "1969-12-31T23:59:59.999999999Z", 1)
	unlimited := finiteScope()
	unlimited.Bindings["11"] = pgstore.UsageBinding{Subscription: subscription, Epochs: []uint64{9}, UnlimitedEpochs: []uint64{9}}
	// The real adapter checks bindings, modes and ranges before touching
	// the DB. A valid batch reaches the nil-pool check, never a socket.
	store := pgstore.New(nil)
	for _, c := range []struct {
		name, body string
		store      usagewire.Store
		scope      pgstore.UsageScope
		want       error
	}{
		{"missing store", finite, nil, finiteScope(), accounting.ErrUnavailable},
		{"valid finite no pool", finite, store, finiteScope(), accounting.ErrUnavailable},
		{"finite requires a grant", noGrant, store, finiteScope(), accounting.ErrConflict},
		{"unlimited cannot debit a grant", finite, store, unlimited, accounting.ErrConflict},
		{"valid unlimited no pool", noGrant, store, unlimited, accounting.ErrUnavailable},
		{"DB counter range", large, store, finiteScope(), accounting.ErrOverflow},
		{"DB time range", preEpoch, store, finiteScope(), accounting.ErrOverflow},
	} {
		t.Run(c.name, func(t *testing.T) {
			ack, err := usagewire.Apply(t.Context(), c.store, c.scope, []byte(c.body))
			if ack != nil || err != c.want {
				t.Fatalf("ACK present=%t, err=%v; want nil, %v", ack != nil, err, c.want)
			}
		})
	}
}
