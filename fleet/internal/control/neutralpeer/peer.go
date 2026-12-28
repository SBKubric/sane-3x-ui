// Package neutralpeer binds verified TLS client leaves to neutral E02 identities.
package neutralpeer

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"reflect"
	"regexp"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
)

var (
	uuid        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	decimal     = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	fingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func nilInterface(value any) bool {
	switch v := reflect.ValueOf(value); v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// New snapshots the configured bindings without consulting the owner repository.
// The resolver accepts only the verified leaf supplied by heartbeat's TLS boundary.
func New(repo enrollment.Repository, bindings []enrollment.Identity) (heartbeat.ResolvePeer, error) {
	return newResolver(repo, bindings, time.Now)
}

func newResolver(repo enrollment.Repository, bindings []enrollment.Identity, now func() time.Time) (heartbeat.ResolvePeer, error) {
	if nilInterface(repo) {
		return nil, enrollment.ErrUnavailable
	}
	if len(bindings) == 0 {
		return nil, enrollment.ErrInvalidSyntax
	}
	byFingerprint := make(map[string]enrollment.Identity, len(bindings))
	nodes := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		if !uuid.MatchString(binding.NodeID) || !fingerprint.MatchString(binding.Fingerprint) ||
			!uuid.MatchString(binding.Incarnation) || !decimal.MatchString(binding.Generation) {
			return nil, enrollment.ErrInvalidSyntax
		}
		_, duplicateNode := nodes[binding.NodeID]
		_, duplicateFingerprint := byFingerprint[binding.Fingerprint]
		if duplicateNode || duplicateFingerprint {
			return nil, enrollment.ErrInvalidSyntax
		}
		nodes[binding.NodeID] = struct{}{}
		byFingerprint[binding.Fingerprint] = binding
	}
	return func(ctx context.Context, leaf *x509.Certificate) (enrollment.PeerEvidence, error) {
		if leaf == nil || len(leaf.Raw) == 0 {
			return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
		}
		sum := sha256.Sum256(leaf.Raw)
		id, ok := byFingerprint[hex.EncodeToString(sum[:])]
		if !ok || !validAt(leaf, now()) {
			return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
		}
		err := verifyOwner(ctx, repo, id)
		if err == enrollment.ErrUnavailable {
			return enrollment.PeerEvidence{}, err
		}
		// A lock or commit can outlast the remaining certificate validity.
		if !validAt(leaf, now()) {
			return enrollment.PeerEvidence{}, enrollment.ErrUnauthenticated
		}
		if err != nil {
			return enrollment.PeerEvidence{}, err
		}
		return enrollment.PeerEvidence{VerifiedMTLS: true, Identity: id}, nil
	}, nil
}

func verifyOwner(ctx context.Context, repo enrollment.Repository, id enrollment.Identity) error {
	if ctx == nil || ctx.Err() != nil {
		return enrollment.ErrUnavailable
	}
	var calls int
	var decision error
	err := repo.Transact(ctx, func(tx enrollment.Tx) error {
		calls++
		if calls != 1 {
			return enrollment.ErrUnavailable
		}
		decision = checkCurrent(tx, id)
		return decision
	})
	// An owner decision survives only if the transaction completed according
	// to the repository contract. Never expose an adapter or commit error.
	if calls != 1 || err != decision || ctx.Err() != nil {
		return enrollment.ErrUnavailable
	}
	return decision
}

func checkCurrent(tx enrollment.Tx, id enrollment.Identity) error {
	if nilInterface(tx) {
		return enrollment.ErrUnavailable
	}
	n, found, err := tx.Node(id.NodeID)
	if err != nil {
		return enrollment.ErrUnavailable
	}
	if !found || !n.Active || n.NodeID != id.NodeID || n.Current.NodeID != id.NodeID ||
		n.Current.Fingerprint != id.Fingerprint || !uuid.MatchString(n.Current.Incarnation) ||
		!decimal.MatchString(n.Current.Generation) {
		return enrollment.ErrUnauthenticated
	}
	if n.Status != enrollment.PendingApproval && n.Status != enrollment.Unassigned {
		return enrollment.ErrScopeDenied
	}
	if n.Current != id {
		return enrollment.ErrStaleRevision
	}
	return nil
}

// The leaf is valid from NotBefore up to, but not including, NotAfter.
func validAt(leaf *x509.Certificate, now time.Time) bool {
	return !now.IsZero() && !leaf.NotBefore.IsZero() && !leaf.NotAfter.IsZero() &&
		!now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter)
}
