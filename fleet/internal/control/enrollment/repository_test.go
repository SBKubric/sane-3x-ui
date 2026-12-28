package enrollment

import (
	"context"
	"errors"
	"maps"
	"sync"
)

var errRepo = errors.New("synthetic adapter diagnostic: not safe to disclose")

// memoryRepo serializes transactions and publishes copies only after a
// successful callback and commit. All values in the maps are copy-safe.
type memoryRepo struct {
	mu      sync.Mutex
	invites map[string]Invite
	nodes   map[string]NodeRecord
	fault   string
}

type memoryTx struct {
	invites map[string]Invite
	nodes   map[string]NodeRecord
	fault   string
}

var _ Repository = (*memoryRepo)(nil)

func (r *memoryRepo) Transact(ctx context.Context, apply func(Tx) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := &memoryTx{invites: maps.Clone(r.invites), nodes: maps.Clone(r.nodes), fault: r.fault}
	if err := apply(tx); err != nil {
		return err
	}
	if r.fault == "commit" {
		return errRepo
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.invites, r.nodes = tx.invites, tx.nodes
	return nil
}

func (tx *memoryTx) Invite(id string) (Invite, bool, error) {
	v, ok := tx.invites[id]
	return v, ok, nil
}

func (tx *memoryTx) Node(id string) (NodeRecord, bool, error) {
	v, ok := tx.nodes[id]
	return v, ok, nil
}

func (tx *memoryTx) ConsumeInvite(id string) error {
	v, ok := tx.invites[id]
	if !ok || v.Consumed || v.Revoked {
		return errRepo
	}
	v.Consumed = true
	tx.invites[id] = v
	return nil
}

func (tx *memoryTx) PutNode(record NodeRecord) error {
	if tx.fault == "node-write" {
		return errRepo
	}
	tx.nodes[record.NodeID] = record
	return nil
}
