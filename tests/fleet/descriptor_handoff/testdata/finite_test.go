//go:build fleet_descriptor_handoff && fleet_publication_pg

// Finite joint read: a still-valid stored 0/17 usage header must not be served
// once the finite ledger is exhausted. Run alone by postgres.sh, on its own
// freshly created synthetic database (newFiniteLab). Every value is synthetic;
// failures print fixed step names only.
package descriptorhandoff_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

const (
	finiteHeader   = "upload=0; download=17; total=20; expire=0"
	finiteRevision = "9007199254741901"
	finiteObject   = "fixture-pg-finite-object-1"
	finiteDenied   = `{"code":"SCOPE_DENIED","message":"Access denied","retryable":false}`
)

// wantFinite is wantVLESS with the finite logical header (total=20).
func wantFinite(t *testing.T, rec *httptest.ResponseRecorder, body string) {
	t.Helper()
	r := rec.Result()
	if r.StatusCode != http.StatusOK || rec.Body.String() != body ||
		!slices.Equal(r.Header.Values("Subscription-Userinfo"), []string{finiteHeader}) ||
		r.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		r.Header.Get("Vary") != "User-Agent" || r.Header.Get("Cache-Control") != "no-store, private" || len(r.Header) != 4 {
		t.Fatalf("expected the exact VLESS list and the finite logical header, got status %d", r.StatusCode)
	}
}

func TestFiniteFeedDebit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	l := newFiniteLab(t, ctx)
	store := pgstore.New(l.db)

	// A fresh publication whose owner receipt, entitlement and snapshot all carry
	// the same finite quota of 20, with no expiry and no synthetic disable.
	m := newManagedJourney(t)
	x := m.x
	const quota, epoch = 20, 11
	x.j.authority.Entitlement.QuotaBytes = "20"
	x.j.authority.Receipt.Header.QuotaBytes = "20"
	base := x.publications.records[x.pub]
	base.Snapshot.Header.QuotaBytes = "20"
	x.publications.records[x.pub] = base
	m.publish(finiteRevision, finiteObject, [2]string{}, nil)
	pk := handoff.PublicationKey{Scope: x.owner.scope, Revision: finiteRevision, ObjectID: finiteObject}
	ref := pinnedRef(1901)
	l.pins[pk] = ref
	l.secrets = append(l.secrets, finiteObject, ref)

	sub := x.owner.scope.SubscriptionID
	rc := *x.j.authority.Receipt
	at := time.Date(2026, time.December, 24, 11, 0, 0, 0, time.UTC)
	ent := x.j.authority.Entitlement
	if sub != pgPubSubscription || rc.Revision != finiteRevision || rc.Header.QuotaBytes != "20" || rc.Header.ExpiresAt != nil ||
		rc.Header.PendingDurationMs != "" || rc.Header.Usage.UpBytes != "0" || rc.Header.Usage.DownBytes != "17" ||
		rc.Header.Usage.Reason != "" || !rc.Header.Usage.ObservedAt.Equal(at) ||
		ent.QuotaBytes != "20" || ent.ExpiresAt != nil || !ent.Enabled || len(ent.DisableReasons) != 0 {
		t.Fatal("unexpected finite owner fixture")
	}

	// balance is an independent SELECT of the scoped epoch, never the writer's view.
	balance := func(step string, spent, reserved int64) {
		t.Helper()
		var q, s, r, qu int64
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT quota, spent, reserved, quarantined FROM fleet_accounting.ledger
WHERE subscription_id = $1 AND epoch = $2`, sub, epoch).Scan(&q, &s, &r, &qu), "ledger "+step)
		if q != quota || s != spent || r != reserved || qu != 0 {
			t.Fatal("unexpected ledger balance: " + step)
		}
	}

	pgMust(t, store.Open(ctx, sub, epoch, accounting.Quota{Bytes: quota}, 0), "open finite epoch")
	balance("open", 0, 0)

	type real struct {
		is    accounting.Issuer
		local string
		grant accounting.Receipt
	}
	reals := map[int]*real{}
	for _, n := range []int{701, 702} {
		is := accounting.Issuer{Chain: usageID(1, n), Node: usageID(2, n), Assignment: usageID(3, n), Generation: 1, Incarnation: usageID(4, n)}
		c, err := store.Claim(ctx, pgstore.ClaimScope{Issuer: is, Policy: accounting.Policy{Subscription: sub, Epoch: epoch,
			Quota: accounting.Quota{Bytes: quota}, AllowClaims: true}},
			accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: usageID(5, n), Desired: 10}, at)
		if err != nil || c.Pending || c.Grant.ID == "" || c.Grant.Amount != 10 {
			t.Fatal("expected a real granted claim")
		}
		reals[n] = &real{is: is, local: "fixture-finite-local", grant: c.Grant}
	}
	balance("two grants", 0, 20)

	// apply sends one debit with the stream's own grant; the ACK must be exactly seq.
	apply := func(n int, seq, down uint64) {
		t.Helper()
		r := reals[n]
		b := pgstore.UsageBinding{Subscription: sub, Epochs: []uint64{epoch}}
		e := accounting.Event{Subscription: sub, Epoch: epoch, Down: down, ObservedAt: at, GrantID: r.grant.ID,
			LocalCredential: r.local, Seq: seq}
		ack, err := store.ApplyUsage(ctx, pgstore.UsageScope{Issuer: r.is, Bindings: map[string]pgstore.UsageBinding{r.local: b}},
			accounting.Batch{Incarnation: r.is.Incarnation, FirstSeq: seq, Events: []accounting.Event{e}})
		if err != nil || ack != seq {
			t.Fatal("unexpected usage acknowledgement")
		}
	}
	apply(701, 1, 7)
	apply(701, 1, 7) // exact replay
	balance("stream 701 seq 1", 7, 13)
	apply(702, 1, 10)
	apply(702, 1, 10)
	balance("at 17", 17, 3)

	rep := func(n int, minAck uint64) pgusage.Reporter {
		is := reals[n].is
		return pgusage.Reporter{Chain: is.Chain, Incarnation: is.Incarnation, Node: is.Node, Assignment: is.Assignment,
			Generation: is.Generation, MinAck: minAck}
	}
	floor := uint64(1)
	cover := func() pgusage.Coverage {
		return pgusage.Coverage{Subscription: sub, Epoch: epoch, VerifiedAt: rc.AsOf, ValidUntil: rc.ValidUntil.Add(time.Hour),
			Reporters: []pgusage.Reporter{rep(701, floor), rep(702, 1)}}
	}
	begin := func() *sql.Tx {
		t.Helper()
		tx, err := l.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		pgMust(t, err, "begin read transaction")
		return tx
	}

	// The proof is confirmed and recorded only at 17.
	tx := begin()
	proof, err := pgread.ConfirmUsage(ctx, tx, pk, &rc, cover())
	_ = tx.Rollback()
	pgMust(t, err, "confirm usage")
	pgMust(t, pgread.RecordUsage(ctx, l.db, proof, ref), "record usage")

	clock := x.j.authority.Context.Now
	now := func() time.Time { return clock }
	source := func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		v, err := l.owner(m)(ctx, tx, key)
		if err != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, err
		}
		return v, cover(), nil
	}
	objects := 0
	protected := l.object(m)
	counted := func(ctx context.Context, tx *sql.Tx, k handoff.PublicationKey, s string) (pgread.Protected, error) {
		objects++
		return protected(ctx, tx, k, s)
	}
	var hs [2]http.Handler
	for i, b64 := range []bool{false, true} {
		load := pgread.New(l.db, pgread.StoredOwner(source, now), counted)
		hs[i] = handoff.NewManaged(handoff.ManagedConfig{
			Authenticator: managedAuth{m},
			Load: func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
				l.loads++
				return load(ctx, key)
			},
			Query:        feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
			Now:          now,
			EncodeBase64: b64,
		})
	}

	served := func(step string) {
		t.Helper()
		for i, b64 := range []bool{false, true} {
			objects = 0
			rec := l.get(m, hs[i])
			body := clientA + "\n" + clientB + "\n"
			if b64 {
				body = base64.StdEncoding.EncodeToString([]byte(body))
			}
			wantFinite(t, rec, body)
			if l.loads != 1 || !slices.Equal(m.authPaths, []string{managedTarget, managedTarget}) || objects != 1 {
				t.Fatal("expected one load, two authentications and one object read: " + step)
			}
			l.wantProbes(t, true)
		}
	}
	denied := func(step string) {
		t.Helper()
		for _, h := range hs {
			rec := l.get(m, h)
			r := rec.Result()
			hasUsage := len(r.Header.Values("Subscription-Userinfo")) != 0
			if r.StatusCode != http.StatusForbidden || rec.Body.String() != finiteDenied || hasUsage ||
				r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cache-Control") != "no-store, private" ||
				len(r.Header) != 2 || strings.Contains(rec.Body.String(), "vless://") {
				t.Fatalf("expected the fixed 403 without a logical header: %s (status %d, usage header present %t)",
					step, r.StatusCode, hasUsage)
			}
			noProtectedIn(t, rec)
			l.noStoredIn(t, rec)
			if l.loads != 1 {
				t.Fatal("expected exactly one load: " + step)
			}
		}
	}

	// At 17 the stored 0/17 header is still served, plain and Base64.
	served("at 17")

	// 19 spent, 1 reserved: the original 17 is still served; only exhaustion denies.
	apply(701, 2, 2)
	balance("at 19", 19, 1)
	floor = 2
	served("at 19")

	// An independent owner quota of 21 cannot be served: 503 before any object access.
	x.j.authority.Entitlement.QuotaBytes = "21"
	objects = 0
	l.wantFailure(t, m, hs, false, "UNTRUSTED_SNAPSHOT")
	if objects != 0 {
		t.Fatal("an object callback ran on an owner quota mismatch")
	}
	x.j.authority.Entitlement.QuotaBytes = "20"
	served("owner quota restored")

	// 20 spent, nothing reserved: exhausted. Replay is exact and changes nothing.
	apply(701, 3, 1)
	apply(701, 3, 1)
	balance("exhausted", 20, 0)
	floor = 3
	denied("exhausted")

	// Incomplete coverage stays 503; restoring the exact floor gives 403 again.
	floor = 4
	objects = 0
	l.wantFailure(t, m, hs, false, "UNTRUSTED_SNAPSHOT")
	if objects != 0 {
		t.Fatal("an object callback ran before refusal")
	}
	floor = 3
	denied("restored floor")
	balance("unchanged after reads", 20, 0)

	// The synthetic entitlement was never mutated by any request.
	if ent.QuotaBytes != "20" || ent.ExpiresAt != nil || !ent.Enabled || len(ent.DisableReasons) != 0 ||
		x.j.authority.Entitlement.QuotaBytes != "20" || x.j.authority.Entitlement.ExpiresAt != nil ||
		!x.j.authority.Entitlement.Enabled || len(x.j.authority.Entitlement.DisableReasons) != 0 {
		t.Fatal("the synthetic entitlement changed")
	}
}
