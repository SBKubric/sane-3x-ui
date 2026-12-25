package topology

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func fixture(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "contracts", "v1", "ct", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	decode(t, data, into)
}

func decode(t *testing.T, data []byte, into any) {
	t.Helper()
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func wire(t *testing.T, name string, into any) {
	t.Helper()
	var input struct{ Cases []struct{ Name, Wire string } }
	fixture(t, "wire.json", &input)
	for _, c := range input.Cases {
		if c.Name == name {
			decode(t, []byte(c.Wire), into)
			return
		}
	}
	t.Fatalf("no CT wire vector %q", name)
}

func TestCTGraph(t *testing.T) {
	var desired Graph
	wire(t, "new-chain-desired", &desired)
	var legacy struct {
		TopologyMode Mode
		Desired      Graph
	}
	wire(t, "legacy-no-edge-or-inner-preserved", &legacy)
	var input struct {
		Assignments []Assignment
		Cases       []struct {
			Name, Chain, UnknownNode, PendingNode, OmitNode string
			OmitNodes                                       []string
			DesiredOverrides                                json.RawMessage
			AssignmentOverrides                             []struct {
				NodeID string
				Fields json.RawMessage
			}
			ExtraAssignment, OtherAssignment *Assignment
			OtherEffective                   bool
			Expected                         struct {
				Code         Code
				ActivePath   []string
				StandbyPaths [][]string
			}
		}
	}
	fixture(t, "graph.json", &input)
	for _, c := range input.Cases {
		t.Run(c.Name, func(t *testing.T) {
			g := desired
			if c.Chain != "" {
				g = legacy.Desired
			}
			g.BridgeNodeIDs = slices.Clone(g.BridgeNodeIDs)
			g.StandbyEdgeNodeIDs = slices.Clone(g.StandbyEdgeNodeIDs)
			if c.DesiredOverrides != nil {
				var overrides map[string]json.RawMessage
				decode(t, c.DesiredOverrides, &overrides)
				if string(overrides["activeEdgeNodeId"]) == "null" {
					g.ActiveEdgeNodeID = ""
				}
				decode(t, c.DesiredOverrides, &g)
			}
			if c.Chain != "" {
				got, err := ReadRoutes(legacy.TopologyMode, g)
				if err != nil || !slices.Equal(got.ActivePath, c.Expected.ActivePath) || !slices.EqualFunc(got.StandbyPaths, c.Expected.StandbyPaths, slices.Equal[[]string]) {
					t.Fatalf("legacy routes: %+v, %v; want %+v", got, err, c.Expected)
				}
				_, err = ReadRoutes(Managed, g)
				wantCode(t, err, InvalidGraph)
				return
			}
			inventory := make(Inventory)
			assignments := make([]Assignment, 0, len(input.Assignments)+1)
			for _, a := range input.Assignments {
				inventory[a.NodeID] = true
				if a.NodeID == c.OmitNode {
					continue
				}
				for _, o := range c.AssignmentOverrides {
					if a.NodeID == o.NodeID {
						a.Position = clonePosition(a.Position)
						decode(t, o.Fields, &a)
					}
				}
				assignments = append(assignments, a)
			}
			delete(inventory, c.UnknownNode)
			if c.PendingNode != "" {
				var n struct{ NodeID, Status string }
				wire(t, c.PendingNode, &n)
				if n.Status != "PENDING_APPROVAL" {
					t.Fatalf("fixture is not pending: %+v", n)
				}
				if _, present := inventory[n.NodeID]; !present {
					t.Fatal("pending node is not a declared slot")
				}
				inventory[n.NodeID] = false
				if _, err := ValidateNew(g, inventory); err != nil {
					t.Fatalf("pending draft: %v", err)
				}
			}
			if c.ExtraAssignment != nil {
				assignments = append(assignments, *c.ExtraAssignment)
			}
			if c.OtherEffective {
				assignments = append(assignments, *c.OtherAssignment)
			}
			before := slices.Clone(assignments)
			got, err := ValidateEffective(input.Assignments[0].ChainID, g, inventory, assignments)
			wantCode(t, err, c.Expected.Code)
			if !reflect.DeepEqual(before, assignments) {
				t.Fatal("validation changed the assignments")
			}
			if err == nil && (!slices.Equal(got.ActivePath, c.Expected.ActivePath) || !slices.EqualFunc(got.StandbyPaths, c.Expected.StandbyPaths, slices.Equal[[]string])) {
				t.Fatalf("routes %+v; want %+v", got, c.Expected)
			}
		})
	}
}

func clonePosition(p *int) *int {
	if p == nil {
		return nil
	}
	i := *p
	return &i
}

func wantCode(t *testing.T, err error, code Code) {
	t.Helper()
	if code == "" {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	} else if !errors.Is(err, code) {
		t.Fatalf("error %v; want %s", err, code)
	}
}
