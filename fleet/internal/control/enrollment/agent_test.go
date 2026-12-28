package enrollment

import (
	"context"
	"reflect"
	"testing"
)

const (
	chainA      = "c7000000-0000-4000-8000-000000000018"
	assignmentA = "c7000000-0000-4000-8000-000000000019"
)

func neutralOffer() CapabilityOffer {
	return CapabilityOffer{
		ProtocolVersions: []string{"2", "1"},
		Capabilities:     []string{"ROLE_REAL", "PROFILE_DESCRIPTOR_V1", "FIXTURE_UNKNOWN"},
		Protocols:        []string{"WG"},
	}
}

func TestNeutralCapabilitiesOnlyBeforeAndAfterApproval(t *testing.T) {
	svc, repo, guard, auth := pending(t)
	ctx := context.Background()
	peer := PeerEvidence{VerifiedMTLS: true, Identity: guard.Identity}
	own := AgentTarget{NodeID: nodeA}
	assigned := AgentTarget{NodeID: nodeA, ChainID: chainA, AssignmentID: assignmentA}
	want := CapabilitySelection{ProtocolVersion: "1", Capabilities: []string{"ROLE_REAL"}, Protocols: []string{"WG"}}

	for _, status := range []Status{PendingApproval, Unassigned} {
		t.Run(string(status), func(t *testing.T) {
			before := repo.nodes[nodeA]
			got, err := svc.Agent(ctx, ReportNeutralCapability, own, peer, neutralOffer())
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("neutral report = %+v, %v; want %+v", got, err, want)
			}
			for _, tc := range []struct {
				action AgentAction
				target AgentTarget
			}{
				{OwnAssignment, assigned}, {RealBusiness, assigned}, {"unknown", own},
				{OwnAssignment, own}, {RealBusiness, own}, {ReportNeutralCapability, assigned},
				{ReportNeutralCapability, AgentTarget{NodeID: nodeB}},
			} {
				got, err := svc.Agent(ctx, tc.action, tc.target, peer, neutralOffer())
				if err != ErrScopeDenied || !reflect.DeepEqual(got, CapabilitySelection{}) {
					t.Fatalf("%s: unauthorized result = %+v, %v", tc.action, got, err)
				}
			}
			if repo.nodes[nodeA] != before {
				t.Fatal("capability report changed the node binding or lifecycle")
			}
		})
		if status == PendingApproval {
			if _, err := svc.Approve(ctx, nodeA, guard, auth); err != nil {
				t.Fatalf("approve: %v", err)
			}
		}
	}
}

func TestNeutralReportsRequireCurrentAuthenticatedBindingAndFence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*PeerEvidence, *NodeRecord)
		want   error
	}{
		{"missing mTLS", func(p *PeerEvidence, _ *NodeRecord) { p.VerifiedMTLS = false }, ErrUnauthenticated},
		{"cross-chain mTLS", func(p *PeerEvidence, _ *NodeRecord) { p.ChainID = chainA }, ErrScopeDenied},
		{"cross-assignment mTLS", func(p *PeerEvidence, _ *NodeRecord) { p.AssignmentID = assignmentA }, ErrScopeDenied},
		{"node in peer differs", func(p *PeerEvidence, _ *NodeRecord) { p.Identity.NodeID = nodeB }, ErrScopeDenied},
		{"wrong fingerprint", func(p *PeerEvidence, _ *NodeRecord) { p.Identity.Fingerprint = "fingerprint-b" }, ErrUnauthenticated},
		{"stale generation", func(p *PeerEvidence, _ *NodeRecord) { p.Identity.Generation = "6" }, ErrStaleRevision},
		{"stale incarnation", func(p *PeerEvidence, _ *NodeRecord) { p.Identity.Incarnation = incB }, ErrStaleRevision},
		{"rotated fingerprint", func(_ *PeerEvidence, n *NodeRecord) { n.Current.Fingerprint = "fingerprint-b" }, ErrUnauthenticated},
		{"advanced generation", func(_ *PeerEvidence, n *NodeRecord) { n.Current.Generation = "8" }, ErrStaleRevision},
		{"revoked", func(_ *PeerEvidence, n *NodeRecord) { n.Active = false }, ErrUnauthenticated},
		{"no longer neutral", func(_ *PeerEvidence, n *NodeRecord) { n.Status = "ASSIGNED" }, ErrScopeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, guard, _ := pending(t)
			ctx := context.Background()
			target := AgentTarget{NodeID: nodeA}
			peer := PeerEvidence{VerifiedMTLS: true, Identity: guard.Identity}
			if _, err := svc.Agent(ctx, ReportNeutralCapability, target, peer, neutralOffer()); err != nil {
				t.Fatalf("initial report: %v", err)
			}
			n := repo.nodes[nodeA]
			tc.change(&peer, &n)
			repo.nodes[nodeA] = n
			got, err := svc.Agent(ctx, ReportNeutralCapability, target, peer, neutralOffer())
			if err != tc.want || !reflect.DeepEqual(got, CapabilitySelection{}) || repo.nodes[nodeA] != n {
				t.Fatalf("report with stale or unauthorized evidence = %+v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestNeutralCapabilityOfferFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*CapabilityOffer)
		want   error
	}{
		{"unsupported major", func(o *CapabilityOffer) { o.ProtocolVersions = []string{"2"} }, ErrUnsupportedProtocol},
		{"aliased version", func(o *CapabilityOffer) { o.ProtocolVersions = []string{"1", "01"} }, ErrInvalidSyntax},
		{"duplicate version", func(o *CapabilityOffer) { o.ProtocolVersions = []string{"1", "1"} }, ErrInvalidSyntax},
		{"absent versions", func(o *CapabilityOffer) { o.ProtocolVersions = nil }, ErrInvalidSyntax},
		{"invalid token", func(o *CapabilityOffer) { o.Capabilities = []string{"fixture-only-not-a-credential"} }, ErrInvalidSyntax},
		{"unsupported traffic spelling", func(o *CapabilityOffer) { o.Protocols = []string{"wireguard"} }, ErrInvalidSyntax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, guard, _ := pending(t)
			offer := neutralOffer()
			tc.change(&offer)
			got, err := svc.Agent(context.Background(), ReportNeutralCapability, AgentTarget{NodeID: nodeA}, PeerEvidence{VerifiedMTLS: true, Identity: guard.Identity}, offer)
			if err != tc.want || !reflect.DeepEqual(got, CapabilitySelection{}) {
				t.Fatalf("invalid offer = %+v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
