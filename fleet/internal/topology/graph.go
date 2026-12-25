// Package topology plans Fleet topology changes from caller-owned snapshots.
// It does not own CT wire decoding, identities, durable state, or execution.
package topology

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Code is a C0 error category, not an HTTP response.
type Code string

func (c Code) Error() string { return string(c) }

const (
	InvalidGraph      Code = "INVALID_GRAPH"
	Conflict          Code = "CONFLICT"
	StaleRevision     Code = "STALE_REVISION"
	Unavailable       Code = "UNAVAILABLE"
	UntrustedSnapshot Code = "UNTRUSTED_SNAPSHOT"
	ScopeDenied       Code = "SCOPE_DENIED"
)

// Mode is trusted catalog provenance, never a draft input.
type Mode string

const (
	Managed       Mode = "MANAGED"
	LegacyAdopted Mode = "LEGACY_ADOPTED"
)

type Role string
type Activation string

const (
	Real    Role       = "REAL"
	Bridge  Role       = "BRIDGE"
	Edge    Role       = "EDGE"
	Active  Activation = "ACTIVE"
	Standby Activation = "STANDBY"
)

// Graph is the topology subset of CT desired: links are derived, not client-supplied.
// The empty active edge represents CT null for existing legacy reads only.
type Graph struct {
	RealNodeID, ActiveEdgeNodeID      string
	BridgeNodeIDs, StandbyEdgeNodeIDs []string
}

// Inventory maps registered node IDs to approval. Absent IDs are not registered.
type Inventory map[string]bool

// Binding identifies one assignment generation. Local hop IDs are not identities here.
type Binding struct {
	NodeID, ChainID, AssignmentID, Generation string
}

// Assignment is the route subset of CT Assignment. Position is a bridge index
// (edge to real); empty Activation and NextHop represent CT null.
type Assignment struct {
	Binding
	Role       Role
	Activation Activation
	Position   *int
	NextHop    string
}

// Routes is a structural reading, not health, application or publication proof.
type Routes struct {
	ActivePath   []string
	StandbyPaths [][]string
}

// ReadRoutes preserves existing legacy direct, edge-only, and bridge-only paths.
// It never repairs or writes them and cannot admit a legacy-shaped new draft.
func ReadRoutes(mode Mode, g Graph) (Routes, error) {
	routes, _, err := derive(mode, g)
	return routes, err
}

// ValidateNew validates managed graph shape and registered slots, not readiness.
func ValidateNew(g Graph, inventory Inventory) (Routes, error) {
	routes, _, err := withInventory(g, inventory, false)
	return routes, err
}

// ValidateEffective checks a managed graph against a trusted effective assignment
// view. Include all effective assignments on this chain and for its nodes on
// other chains; exclude history and reservations. Effectiveness is determined by
// the catalog, not inferred from assignment lifecycle status or activation.
func ValidateEffective(chainID string, g Graph, inventory Inventory, assignments []Assignment) (Routes, error) {
	routes, members, err := withInventory(g, inventory, true)
	if err != nil {
		return Routes{}, err
	}
	if !uuid.MatchString(chainID) {
		return Routes{}, InvalidGraph
	}
	seen := make(map[string]bool, len(members))
	assignmentIDs := make(map[string]bool, len(members))
	for _, a := range assignments {
		want, member := members[a.NodeID]
		if a.ChainID != chainID && !member {
			continue
		}
		if a.ChainID != chainID || !member || seen[a.NodeID] || assignmentIDs[a.AssignmentID] ||
			!a.Binding.valid() || a.Role != want.role || a.Activation != want.activation ||
			a.NextHop != want.next || !want.positionMatches(a.Position) {
			return Routes{}, fmt.Errorf("%w: assignment does not match canonical membership/route", InvalidGraph)
		}
		seen[a.NodeID] = true
		assignmentIDs[a.AssignmentID] = true
	}
	if len(seen) != len(members) {
		return Routes{}, fmt.Errorf("%w: missing assignment", InvalidGraph)
	}
	return routes, nil
}

type link struct {
	role       Role
	activation Activation
	position   int
	next       string
}

func (l link) positionMatches(pos *int) bool {
	if l.role != Bridge {
		return pos == nil
	}
	return pos != nil && *pos == l.position
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (b Binding) valid() bool {
	return uuid.MatchString(b.NodeID) && uuid.MatchString(b.ChainID) && uuid.MatchString(b.AssignmentID) && decimal(b.Generation)
}

func decimal(value string) bool {
	if value == "" || len(value) > 1 && value[0] == '0' {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// compareDecimal compares canonical decimal strings without a machine word limit.
func compareDecimal(a, b string) int {
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}

func withInventory(g Graph, inventory Inventory, requireApproved bool) (Routes, map[string]link, error) {
	routes, members, err := derive(Managed, g)
	if err != nil {
		return Routes{}, nil, err
	}
	pending := false
	for id := range members {
		approved, registered := inventory[id]
		if !registered {
			return Routes{}, nil, fmt.Errorf("%w: unregistered member", InvalidGraph)
		}
		pending = pending || !approved
	}
	if requireApproved && pending {
		return Routes{}, nil, fmt.Errorf("%w: member not approved", Conflict)
	}
	return routes, members, nil
}

func derive(mode Mode, g Graph) (Routes, map[string]link, error) {
	if mode != Managed && mode != LegacyAdopted ||
		mode == Managed && len(g.BridgeNodeIDs) == 0 ||
		g.ActiveEdgeNodeID == "" && (mode == Managed || len(g.StandbyEdgeNodeIDs) != 0) {
		return Routes{}, nil, InvalidGraph
	}
	members := make(map[string]link, 2+len(g.BridgeNodeIDs)+len(g.StandbyEdgeNodeIDs))
	add := func(id string, l link) bool {
		if _, present := members[id]; present || !uuid.MatchString(id) {
			return false
		}
		members[id] = l
		return true
	}
	if !add(g.RealNodeID, link{role: Real}) {
		return Routes{}, nil, InvalidGraph
	}
	inner := append(slices.Clone(g.BridgeNodeIDs), g.RealNodeID)
	for i, id := range g.BridgeNodeIDs {
		if !add(id, link{role: Bridge, position: i, next: inner[i+1]}) {
			return Routes{}, nil, InvalidGraph
		}
	}
	routes := Routes{ActivePath: inner}
	if g.ActiveEdgeNodeID != "" {
		if !add(g.ActiveEdgeNodeID, link{role: Edge, activation: Active, next: inner[0]}) {
			return Routes{}, nil, InvalidGraph
		}
		routes.ActivePath = append([]string{g.ActiveEdgeNodeID}, inner...)
	}
	for _, id := range g.StandbyEdgeNodeIDs {
		if !add(id, link{role: Edge, activation: Standby, next: inner[0]}) {
			return Routes{}, nil, InvalidGraph
		}
		routes.StandbyPaths = append(routes.StandbyPaths, append([]string{id}, inner...))
	}
	return routes, members, nil
}
