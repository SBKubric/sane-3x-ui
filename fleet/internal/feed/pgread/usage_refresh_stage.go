package pgread

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

// StageUsageRefresh validates a paired BEFORE/AFTER usage generation, rebinds
// the two already acknowledged immutable old objects to the AFTER publication
// coordinates and usage, and durably records both through RecordSealed. The
// result is ready only after both records succeeded. It grants nothing and
// activates nothing: staged rows stay invisible to live approvals until
// ActivateUsageRefresh. Partial staging is allowed; an exact retry recovers.
// Every failure, including a panic, is zero and exactly feed.ErrUntrustedSnapshot.
func (c *ObjectCodec) StageUsageRefresh(ctx context.Context, publisher *sql.DB, before, after UsageGeneration,
	proofs [2]UsageProof, oldRefs, newRefs [2]string, expected int64, now time.Time) (out UsageRefresh, err error) {
	defer func() {
		if recover() != nil || err != nil {
			out, err = UsageRefresh{}, feed.ErrUntrustedSnapshot
		}
	}()
	if c == nil || c.aead == nil || ctx == nil || publisher == nil || ctx.Err() != nil {
		return UsageRefresh{}, fail
	}
	if _, ok := ctx.Deadline(); !ok {
		return UsageRefresh{}, fail
	}
	tok, err := refreshRows(before, after, expected, now)
	if err != nil || tok.ready || tok.expected != expected {
		return UsageRefresh{}, fail
	}

	bv := [2]handoff.OwnerView{before.List, before.Config}
	av := [2]handoff.OwnerView{after.List, after.Config}
	var oldKeys, newKeys [2]handoff.PublicationKey
	for i := range bv {
		rb, ra := bv[i].Authority.Receipt, av[i].Authority.Receipt
		if rb == nil || ra == nil || !ra.AsOf.Equal(now) {
			return UsageRefresh{}, fail
		}
		oldKeys[i] = pubKeyOf(bv[i])
		newKeys[i] = pubKeyOf(av[i])
		if !validKey(oldKeys[i]) || !validKey(newKeys[i]) || tok.rows[i].key != newKeys[i].Scope ||
			oldKeys[i].Scope != newKeys[i].Scope {
			return UsageRefresh{}, fail
		}
	}

	// Four distinct opaque references.
	all := []string{oldRefs[0], oldRefs[1], newRefs[0], newRefs[1]}
	for i, r := range all {
		if !validUUID(r) || slices.Index(all, r) != i {
			return UsageRefresh{}, fail
		}
	}

	// Exact, independent AFTER proofs, one per distinct new publication.
	for i := range proofs {
		p := proofs[i]
		if !p.ok || p.key != newKeys[i] || !sameReceipt(p.receipt, *av[i].Authority.Receipt) ||
			p.epoch != after.Coverage.Epoch || !sameRoster(p.reporters, after.Coverage.Reporters) ||
			len(p.reporters) != len(after.Coverage.Reporters) {
			return UsageRefresh{}, fail
		}
	}
	if proofs[0].key == proofs[1].key {
		return UsageRefresh{}, fail
	}

	// Reopen both immutable old records in one read-only repeatable-read tx.
	var olds [2]Protected
	tx, err := publisher.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil || tx == nil {
		return UsageRefresh{}, fail
	}
	defer func() { _ = tx.Rollback() }()
	read := c.StoredObject()
	for i := range olds {
		o, err := read(ctx, tx, oldKeys[i], oldRefs[i])
		if err != nil || o.Ref != oldRefs[i] || o.Publication.Key != oldKeys[i] {
			return UsageRefresh{}, fail
		}
		olds[i] = o
	}
	if tx.Commit() != nil || ctx.Err() != nil {
		return UsageRefresh{}, fail
	}

	// Validate every old record, build and validate every new one, before writes.
	var news [2]Protected
	for i := range olds {
		if !oldMatches(olds[i].Publication.Snapshot, *bv[i].Authority.Receipt) {
			return UsageRefresh{}, fail
		}
		if !projects(oldKeys[i].Scope, bv[i], olds[i].Publication, olds[i].Fragments, olds[i].Missing, now) {
			return UsageRefresh{}, fail
		}
		n := rebind(olds[i], newKeys[i], newRefs[i], *av[i].Authority.Receipt)
		if !newMatches(n.Publication.Snapshot, *av[i].Authority.Receipt) ||
			!projects(newKeys[i].Scope, av[i], n.Publication, n.Fragments, n.Missing, now) {
			return UsageRefresh{}, fail
		}
		news[i] = n
	}

	for i := range news {
		if ctx.Err() != nil || c.RecordSealed(ctx, publisher, proofs[i], av[i], news[i]) != nil {
			return UsageRefresh{}, fail
		}
	}
	if ctx.Err() != nil {
		return UsageRefresh{}, fail
	}
	tok.ready = true
	return tok, nil
}

func pubKeyOf(v handoff.OwnerView) handoff.PublicationKey {
	rc := v.Authority.Receipt
	return handoff.PublicationKey{
		Scope: delivery.ReadKey{AccountID: rc.AccountID, SubscriptionID: rc.SubscriptionID,
			BearerRevision: rc.BearerRevision, Representation: rc.Representation},
		Revision: rc.Revision, ObjectID: v.ObjectID}
}

func sameHeaderScalars(a, b feed.Header) bool {
	if (a.ExpiresAt == nil) != (b.ExpiresAt == nil) || (a.ExpiresAt != nil && !a.ExpiresAt.Equal(*b.ExpiresAt)) {
		return false
	}
	return a.QuotaBytes == b.QuotaBytes && a.PendingDurationMs == b.PendingDurationMs
}

// oldMatches: the reopened old snapshot agrees with the BEFORE receipt.
func oldMatches(s feed.Snapshot, rc feed.Receipt) bool {
	return s.SubscriptionID == rc.SubscriptionID && s.Revision == rc.Revision &&
		s.AsOf.Equal(rc.AsOf) && s.ValidUntil.Equal(rc.ValidUntil) &&
		sameHeaderScalars(s.Header, rc.Header) && sameUsage(s.Header.Usage, rc.Header.Usage)
}

// newMatches: the rebound snapshot agrees with the AFTER receipt.
func newMatches(s feed.Snapshot, rc feed.Receipt) bool {
	return oldMatches(s, rc)
}

// rebind clones an old protected object, changing only the reference, key,
// snapshot revision/asOf/usage and the publication of every fragment binding.
func rebind(o Protected, key handoff.PublicationKey, ref string, rc feed.Receipt) Protected {
	s := o.Publication.Snapshot
	s.Revision = key.Revision
	s.AsOf = rc.AsOf
	if e := s.Header.ExpiresAt; e != nil {
		t := *e
		s.Header.ExpiresAt = &t
	}
	s.Header.Usage = rc.Header.Usage
	s.Entries = make([]feed.Candidate, len(o.Publication.Snapshot.Entries))
	for i, e := range o.Publication.Snapshot.Entries {
		if e.Descriptor != nil {
			d := *e.Descriptor
			e.Descriptor = &d
		}
		s.Entries[i] = e
	}
	out := Protected{Ref: ref, Publication: handoff.Publication{Key: key, Snapshot: s}}
	for _, f := range o.Fragments {
		f.Key.Publication = key
		out.Fragments = append(out.Fragments, f)
	}
	for _, m := range o.Missing {
		m.Publication = key
		out.Missing = append(out.Missing, m)
	}
	return out
}

// projects requires the records to form a read set and still project a
// nonempty working feed at the trusted now, on a copy of the authority.
func projects(scope delivery.ReadKey, v handoff.OwnerView, pub handoff.Publication,
	frags []handoff.Fragment, missing []handoff.FragmentKey, now time.Time) bool {
	if _, err := handoff.NewReadSet(handoff.Records{Scope: scope, Owner: v, Publication: pub,
		Fragments: slices.Clone(frags), Missing: slices.Clone(missing)}); err != nil {
		return false
	}
	a := v.Authority
	a.Context.Now = now
	proj, err := feed.Project(pub.Snapshot, a, feed.Query{Representation: scope.Representation,
		Protocols: []string{"VLESS"}})
	return err == nil && len(proj.Entries) > 0
}
