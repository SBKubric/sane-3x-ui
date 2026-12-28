package fairshare

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestUnchangedReferenceVectors(t *testing.T) {
	raw, err := os.ReadFile("../../tests/fleet/fairshare/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Kind  string
		Cases []struct {
			Name      string
			Capacity  json.Number `json:"capacity_Bps"`
			Direction Direction
			Bindings  [][]json.RawMessage
			Frames    map[string][][]json.RawMessage
			Timeline  [][]json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if vectors.Kind != "synthetic_fairshare_vectors" || len(vectors.Cases) == 0 {
		t.Fatal("no reference vectors")
	}
	for _, c := range vectors.Cases {
		t.Run(c.Name, func(t *testing.T) {
			key := Key{Chain: "synthetic-chain", Direction: c.Direction}
			scope := Scope{Key: key, Real: "synthetic-real"}
			config := DirectionConfig{Scope: scope, CapacityBps: literalAmount(t, c.Capacity.String())}
			for _, row := range c.Bindings {
				if len(row) != 3 {
					t.Fatalf("bad binding: %s", row)
				}
				binding := Binding{Alias: vectorAlias(t, row), Technical: string(row[2]) == "null"}
				if !binding.Technical {
					binding.Subscription = decodeVector[string](t, row[2])
				}
				config.Bindings = append(config.Bindings, binding)
			}
			scheduler, err := New([]DirectionConfig{config})
			if err != nil {
				t.Fatal(err)
			}
			frames := make(map[string][]AliasRead, len(c.Frames))
			for name, rows := range c.Frames {
				for _, row := range rows {
					if len(row) != 6 {
						t.Fatalf("bad alias read: %s", row)
					}
					frames[name] = append(frames[name], AliasRead{
						Alias: vectorAlias(t, row), OfferedB: literalAmount(t, string(row[2])),
						AchievedB: literalAmount(t, string(row[3])), BacklogB: literalAmount(t, string(row[4])),
						Queued: decodeVector[bool](t, row[5]),
					})
				}
			}
			previous := uint64(0)
			for _, row := range c.Timeline {
				if len(row) != 5 {
					t.Fatalf("bad timeline row: %s", row)
				}
				through := decodeVector[uint64](t, row[0])
				reads, exists := frames[decodeVector[string](t, row[1])]
				if through <= previous || !exists {
					t.Fatalf("bad timeline segment: %s", row)
				}
				want := Decision{Health: decodeVector[Health](t, row[2]), Reason: decodeVector[Reason](t, row[3])}
				if string(row[4]) != "null" {
					policy := decodeVector[[]json.RawMessage](t, row[4])
					if len(policy) != 3 {
						t.Fatalf("bad policy: %s", policy)
					}
					want.Policy = &Policy{Mode: decodeVector[Mode](t, policy[0]), BudgetBps: literalAmount(t, string(policy[1]))}
					for sub, rate := range decodeVector[map[string]json.Number](t, policy[2]) {
						want.Policy.Rates = append(want.Policy.Rates, Rate{Subscription: sub, BytesPerSecond: literalAmount(t, rate.String())})
					}
					slices.SortFunc(want.Policy.Rates, func(a, b Rate) int { return strings.Compare(a.Subscription, b.Subscription) })
				}
				for second := previous + 1; second <= through; second++ {
					tick := second * TickNS
					got, err := scheduler.Step(key, tick, &Frame{Scope: scope, EndNS: tick, Complete: true, Reads: reads})
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("second %d: got %+v policy=%+v err=%v; want %+v policy=%+v", second, got, got.Policy, err, want, want.Policy)
					}
				}
				previous = through
			}
		})
	}
}

func vectorAlias(t *testing.T, row []json.RawMessage) Alias {
	t.Helper()
	return Alias{Protocol: decodeVector[Protocol](t, row[0]), Name: decodeVector[string](t, row[1])}
}

func decodeVector[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func literalAmount(t *testing.T, value string) Amount {
	t.Helper()
	amount, err := ParseAmount(value)
	if err != nil {
		t.Fatal(err)
	}
	return amount
}
