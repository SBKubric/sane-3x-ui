package enrollment

import (
	"context"
	"time"
)

// Invite is addressed by an internal row ID, never by the raw invite token.
type Invite struct {
	NodeID            string
	ExpiresAt         time.Time
	Consumed, Revoked bool
}

// NodeRecord holds enrollment state and the *current* neutral mTLS binding.
// Enrolled is immutable. Current and Active are owned by the credential
// lifecycle; Active is a registry binding, not evidence that a CA issued a cert.
type NodeRecord struct {
	State
	Enrolled, Current Identity
	Active            bool
}

// Repository runs a callback once, synchronously, on a serializable owner view.
// It commits only if the callback succeeds and returns nil only after commit.
// A callback error must be returned unchanged after rollback. Invite and node
// reads, including absence, must remain valid through writes and commit against
// competing consumes, registration, approval, rotation and revocation. No
// callback may use Tx after returning. An adapter must not silently skip writes.
type Repository interface {
	Transact(ctx context.Context, apply func(Tx) error) error
}

// Tx uses locked/current reads, not cache snapshots. Write failures abort the
// transaction. PutNode inserts or replaces the row keyed by record.NodeID.
type Tx interface {
	Invite(id string) (Invite, bool, error)
	Node(nodeID string) (NodeRecord, bool, error)
	ConsumeInvite(id string) error
	PutNode(record NodeRecord) error
}
