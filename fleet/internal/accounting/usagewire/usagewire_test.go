package usagewire_test

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/usagewire"
)

const (
	goldenDir    = "../../../contracts/v1/ce/"
	firstSeq     = 9007199254740993
	incarnation  = "ce000000-0000-4000-8000-000000000006"
	subscription = "ce000000-0000-4000-8000-000000000002"
	grant        = "ce000000-0000-4000-8000-000000000007"
)

type storeFunc func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error)

func (f storeFunc) ApplyUsage(ctx context.Context, scope pgstore.UsageScope, batch accounting.Batch) (uint64, error) {
	return f(ctx, scope, batch)
}

type mutation struct {
	Name   string
	At     []json.RawMessage
	Set    map[string]json.RawMessage
	Remove []string
}

type wireCase struct {
	Name   string
	Wire   string
	Reject []mutation
}

func readGolden(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(goldenDir + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func goldenCase(t *testing.T, name string) wireCase {
	t.Helper()
	var fixture struct{ Cases []wireCase }
	readGolden(t, "accounting.golden.json", &fixture)
	for _, c := range fixture.Cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no golden case %q", name)
	return wireCase{}
}

func finiteScope() pgstore.UsageScope {
	return pgstore.UsageScope{
		Issuer: accounting.Issuer{
			Chain: "ce000000-0000-4000-8000-000000000004", Node: "ce000000-0000-4000-8000-000000000005",
			Assignment: "ce000000-0000-4000-8000-000000000008", Generation: 13, Incarnation: incarnation,
		},
		Bindings: map[string]pgstore.UsageBinding{"11": {Subscription: subscription, Epochs: []uint64{9}}},
	}
}

// Mutate the checked-in golden representation without decoding JSON numbers
// into float64 or substituting our own wire format.
func mutate(t *testing.T, wire string, m mutation) string {
	t.Helper()
	var obj any
	d := json.NewDecoder(strings.NewReader(wire))
	d.UseNumber()
	if err := d.Decode(&obj); err != nil {
		t.Fatal(err)
	}
	target := obj
	for _, step := range m.At {
		switch node := target.(type) {
		case map[string]any:
			var key string
			if err := json.Unmarshal(step, &key); err != nil {
				t.Fatal(err)
			}
			target = node[key]
		case []any:
			var idx int
			if err := json.Unmarshal(step, &idx); err != nil {
				t.Fatal(err)
			}
			target = node[idx]
		default:
			t.Fatalf("bad golden mutation path: %v", m.At)
		}
	}
	fields, ok := target.(map[string]any)
	if !ok {
		t.Fatalf("golden mutation target is not an object: %v", m.At)
	}
	for _, key := range m.Remove {
		delete(fields, key)
	}
	for key, value := range m.Set {
		fields[key] = value
	}
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func rejectWithoutStore(t *testing.T, wire string, scope pgstore.UsageScope, want error) {
	t.Helper()
	store := storeFunc(func(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error) {
		t.Fatal("rejected input reached ApplyUsage")
		return 0, nil
	})
	ack, err := usagewire.Apply(t.Context(), store, scope, []byte(wire))
	if ack != nil || err != want {
		t.Fatalf("got ACK present=%t, err=%v; want nil, %v", ack != nil, err, want)
	}
}

func TestApplyGoldenWireRejections(t *testing.T) {
	batch := goldenCase(t, "finite-batch-and-large-cursor")
	for _, m := range batch.Reject {
		t.Run(m.Name, func(t *testing.T) {
			rejectWithoutStore(t, mutate(t, batch.Wire, m), finiteScope(), accounting.ErrInvalid)
		})
	}
	event := goldenCase(t, "usage-at-client-boundary")
	for _, m := range event.Reject {
		t.Run(m.Name, func(t *testing.T) {
			wire := `{"agentIncarnation":"` + incarnation + `","firstSeq":"9007199254740993","events":[` + mutate(t, event.Wire, m) + `]}`
			rejectWithoutStore(t, wire, finiteScope(), accounting.ErrInvalid)
		})
	}
}

func TestApplyGoldenFiniteBatch(t *testing.T) {
	body := goldenCase(t, "finite-batch-and-large-cursor").Wire
	wantAck := goldenCase(t, "durable-usage-ack").Wire
	at := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	want := accounting.Batch{Incarnation: incarnation, FirstSeq: firstSeq, Events: []accounting.Event{
		{Seq: firstSeq, Subscription: subscription, LocalCredential: "11", Epoch: 9, GrantID: grant, Up: 7, Down: 3, ObservedAt: at},
		{Seq: firstSeq + 1, Subscription: subscription, LocalCredential: "11", Epoch: 9, GrantID: grant, ObservedAt: at},
	}}
	ctx, scope := t.Context(), finiteScope()
	calls := 0
	store := storeFunc(func(gotCtx context.Context, gotScope pgstore.UsageScope, got accounting.Batch) (uint64, error) {
		calls++
		if gotCtx != ctx || !reflect.DeepEqual(gotScope, scope) || !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong store call: scope=%+v batch=%+v", gotScope, got)
		}
		return firstSeq + 1, nil
	})
	ack, err := usagewire.Apply(ctx, store, scope, []byte(body))
	if err != nil || string(ack) != wantAck || calls != 1 {
		t.Fatalf("Apply returned (%s, %v), calls=%d; want (%s, nil), calls=1", ack, err, calls, wantAck)
	}
}
