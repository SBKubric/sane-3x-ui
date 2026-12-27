package profileack

import "slices"

const descriptorCapability = "PROFILE_DESCRIPTOR_V1"

var realCapabilities = [...]string{"ROLE_REAL", "SCOPED_DESIRED", "APPLIED_ACK", "GENERATION_FENCE"}

type Offer struct {
	ProtocolVersions, Capabilities, Protocols []string
}

type Selection struct {
	ProtocolVersion         string
	Capabilities, Protocols []string
}

// Negotiation binds a stored Selection to the exact authenticated assignment
// inputs. Decision must be the independently resolved CT result for that
// assignment and actual CT-validated Offer, including server support and opt-in;
// it must not be copied from Selection. A CT rejection leaves both Selection
// and Decision at their zero values and supplies an allowed Rejection sentinel.
// A zero Decision with no Rejection is not a base result. This package checks
// the handoff; it does not run CT negotiations.
type Negotiation struct {
	Assignment          Assignment
	Offer               Offer
	Selection, Decision Selection
	Rejection           error // nil on success
}

func (n Negotiation) variant(real Assignment, protocol string) (bool, error) {
	if n.Assignment != real || !trafficProtocol(protocol) {
		return false, ErrScopeDenied
	}
	majorOffered := slices.Contains(n.Offer.ProtocolVersions, "1")
	if n.Rejection != nil {
		if n.Selection.absent() && n.Decision.absent() {
			// CT checks major before role. Check only that priority here;
			// the independently resolved CT decision owns role requirements.
			switch n.Rejection {
			case ErrUnsupportedProtocol:
				if !majorOffered {
					return false, ErrUnsupportedProtocol
				}
			case ErrRoleCapabilityRequired:
				if majorOffered {
					return false, ErrRoleCapabilityRequired
				}
			}
		}
		return false, ErrScopeDenied
	}
	s := n.Selection
	if s.ProtocolVersion != "1" || s.ProtocolVersion != n.Decision.ProtocolVersion || !majorOffered ||
		!hasRealCapabilities(s.Capabilities) || !slices.Contains(s.Protocols, protocol) ||
		!matchesSelection(s.Capabilities, n.Decision.Capabilities, n.Offer.Capabilities, knownCapability) ||
		!matchesSelection(s.Protocols, n.Decision.Protocols, n.Offer.Protocols, trafficProtocol) {
		return false, ErrScopeDenied
	}
	return slices.Contains(s.Capabilities, descriptorCapability), nil
}

func (s Selection) absent() bool {
	return s.ProtocolVersion == "" && s.Capabilities == nil && s.Protocols == nil
}

func hasRealCapabilities(values []string) bool {
	for _, required := range realCapabilities {
		if !slices.Contains(values, required) {
			return false
		}
	}
	return true
}

func matchesSelection(selected, decided, offered []string, known func(string) bool) bool {
	if !slices.Equal(selected, decided) {
		return false
	}
	for i, v := range selected {
		if !known(v) || slices.Contains(selected[:i], v) || !slices.Contains(offered, v) {
			return false
		}
	}
	return true
}

func knownCapability(value string) bool {
	return value == descriptorCapability || value == "ROLE_EDGE" || value == "ROLE_BRIDGE" || slices.Contains(realCapabilities[:], value)
}

func trafficProtocol(value string) bool {
	return value == "VLESS" || value == "AWG" || value == "WG"
}
