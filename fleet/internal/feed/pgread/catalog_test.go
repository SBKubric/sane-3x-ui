package pgread_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Refusal paths only. The successful catalog-linked read needs a real ledger
// and catalog rows and is covered jointly against PostgreSQL, not with SQL mocks.

const (
	cfOwner  = "018f3b5e-7c1a-7d2b-8e3f-0123456789ab"
	cfTarget = "018f3b5e-7c1a-7d2b-8e3f-0123456789ac"
)

// cfPool is the catalog Store's own pool. CatalogOwner must never touch it.
type cfPool struct{ n atomic.Int64 }

func (p *cfPool) Connect(context.Context) (driver.Conn, error) {
	p.n.Add(1)
	return nil, errors.New("pool must not be used")
}
func (p *cfPool) Driver() driver.Driver { return nil }

type cfAuth struct {
	calls int
	acts  []catalog.Action
	ids   []string
	scope catalog.Scope
	err   error
	hook  func()
}

func (a *cfAuth) fn() catalog.Authorize {
	return func(_ context.Context, act catalog.Action, id string) (catalog.Scope, error) {
		a.calls++
		a.acts = append(a.acts, act)
		a.ids = append(a.ids, id)
		if a.hook != nil {
			a.hook()
		}
		return a.scope, a.err
	}
}

type cfEnv struct {
	pool  *cfPool
	auth  *cfAuth
	store *catalog.Store
	w     upWorld
	d     *upDB
	tx    *sql.Tx
	srcN  int
}

func cfNew(t *testing.T, steps ...upStep) *cfEnv {
	t.Helper()
	pool := &cfPool{}
	db := sql.OpenDB(pool)
	t.Cleanup(func() { _ = db.Close() })
	a := &cfAuth{scope: catalog.Scope{OwnerID: cfOwner, TargetID: cfTarget}}
	d, tx := upOpen(t, steps...)
	return &cfEnv{pool: pool, auth: a, store: catalog.New(db, a.fn()), w: upBase(), d: d, tx: tx}
}

// source resolves a trusted current view, optionally altered, and counts calls.
func (e *cfEnv) source(t *testing.T, mut func(*handoff.OwnerView), err error) pgread.CurrentOwner {
	return func(_ context.Context, gt *sql.Tx, k delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		e.srcN++
		if gt != e.tx || k != e.w.key.Scope {
			t.Error("source got a different tx or key")
		}
		if err != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, err
		}
		b := upBase()
		v := handoff.OwnerView{
			Authority: feed.Authority{
				Caller: &feed.Caller{Kind: "FEED_BEARER", AccountID: b.key.Scope.AccountID, SubscriptionID: b.key.Scope.SubscriptionID,
					BearerRevision: b.key.Scope.BearerRevision, CredentialCurrent: true},
				Receipt: &b.rc,
				Context: feed.ReadContext{CurrentAuthorityWatermark: b.rc.AuthorityWatermark},
			},
			ObjectID: b.key.ObjectID,
		}
		if mut != nil {
			mut(&v)
		}
		return v, b.cov, nil
	}
}

func cfClock() time.Time { return upT0.Add(time.Minute) }

func (e *cfEnv) refused(t *testing.T, name string, v handoff.OwnerView, err error) {
	t.Helper()
	if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) {
		t.Errorf("%s: got %v / %+v, want exactly ErrUntrustedSnapshot and zero view", name, err, v)
	}
	if n := e.pool.n.Load(); n != 0 {
		t.Errorf("%s: catalog pool used %d times", name, n)
	}
	if e.d.commits != 0 || e.d.rollbacks != 0 {
		t.Errorf("%s: caller's tx ended by callee", name)
	}
}

func TestCatalogOwnerFailsClosedWithoutDependencies(t *testing.T) {
	var nilCtx context.Context
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	bg := context.Background()
	badKey := delivery.ReadKey{AccountID: "x", SubscriptionID: upSub, BearerRevision: "3", Representation: "plain"}

	type tc struct {
		mk       func(e *cfEnv) pgread.OwnerReader
		ctx      context.Context
		noTx     bool
		key      *delivery.ReadKey
		noSource bool // the source must not even be consulted
	}
	std := func(e *cfEnv) pgread.OwnerReader {
		return pgread.CatalogOwner(e.source(t, nil, nil), e.store, cfClock)
	}
	cases := map[string]tc{
		"nil source": {mk: func(e *cfEnv) pgread.OwnerReader { return pgread.CatalogOwner(nil, e.store, cfClock) }, ctx: bg},
		"nil store": {mk: func(e *cfEnv) pgread.OwnerReader {
			return pgread.CatalogOwner(e.source(t, nil, nil), nil, cfClock)
		}, ctx: bg},
		"store without db": {mk: func(e *cfEnv) pgread.OwnerReader {
			return pgread.CatalogOwner(e.source(t, nil, nil), catalog.New(nil, e.auth.fn()), cfClock)
		}, ctx: bg},
		"nil clock": {mk: func(e *cfEnv) pgread.OwnerReader {
			return pgread.CatalogOwner(e.source(t, nil, nil), e.store, nil)
		}, ctx: bg},
		"nil context": {mk: std, ctx: nilCtx, noSource: true},
		"nil tx":      {mk: std, ctx: bg, noTx: true, noSource: true},
		"canceled":    {mk: std, ctx: canceled, noSource: true},
		"bad key":     {mk: std, ctx: bg, key: &badKey, noSource: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := cfNew(t)
			tx, key := e.tx, e.w.key.Scope
			if c.noTx {
				tx = nil
			}
			if c.key != nil {
				key = *c.key
			}
			v, err := c.mk(e)(c.ctx, tx, key)
			e.refused(t, name, v, err)
			if c.noSource && e.srcN != 0 {
				t.Errorf("source consulted %d times", e.srcN)
			}
			if e.auth.calls != 0 || len(e.d.sqls) != 0 {
				t.Errorf("authorize=%d queries=%d, want none", e.auth.calls, len(e.d.sqls))
			}
		})
	}
}

func TestCatalogOwnerRefusesSourceFailureAndUnboundReceiptBeforeCatalog(t *testing.T) {
	cases := map[string]struct {
		mut func(*handoff.OwnerView)
		err error
	}{
		"source error":           {err: errors.New("source down")},
		"nil receipt":            {mut: func(v *handoff.OwnerView) { v.Authority.Receipt = nil }},
		"other account":          {mut: func(v *handoff.OwnerView) { v.Authority.Receipt.AccountID = upOther }},
		"other sub":              {mut: func(v *handoff.OwnerView) { v.Authority.Receipt.SubscriptionID = upOther }},
		"other bearer":           {mut: func(v *handoff.OwnerView) { v.Authority.Receipt.BearerRevision = "4" }},
		"other repr":             {mut: func(v *handoff.OwnerView) { v.Authority.Receipt.Representation = "other" }},
		"missing caller":         {mut: func(v *handoff.OwnerView) { v.Authority.Caller = nil }},
		"wrong kind":             {mut: func(v *handoff.OwnerView) { v.Authority.Caller.Kind = "EDGE" }},
		"stale caller":           {mut: func(v *handoff.OwnerView) { v.Authority.Caller.CredentialCurrent = false }},
		"foreign caller account": {mut: func(v *handoff.OwnerView) { v.Authority.Caller.AccountID = upOther }},
		"foreign caller sub":     {mut: func(v *handoff.OwnerView) { v.Authority.Caller.SubscriptionID = upOther }},
		"foreign caller bearer":  {mut: func(v *handoff.OwnerView) { v.Authority.Caller.BearerRevision = "4" }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := cfNew(t)
			r := pgread.CatalogOwner(e.source(t, c.mut, c.err), e.store, cfClock)
			v, err := r(context.Background(), e.tx, e.w.key.Scope)
			e.refused(t, name, v, err)
			if e.srcN != 1 {
				t.Errorf("source resolved %d times, want exactly once", e.srcN)
			}
			if e.auth.calls != 0 || len(e.d.sqls) != 0 {
				t.Errorf("catalog consulted before binding: authorize=%d queries=%d", e.auth.calls, len(e.d.sqls))
			}
		})
	}
}

func TestCatalogOwnerAuthorizationFailuresRefuseBeforeSQL(t *testing.T) {
	cases := map[string]func(*cfAuth, context.CancelFunc){
		"callback error": func(a *cfAuth, _ context.CancelFunc) { a.err = errors.New("denied") },
		"bad scope":      func(a *cfAuth, _ context.CancelFunc) { a.scope.OwnerID = "" },
		"canceled in cb": func(a *cfAuth, c context.CancelFunc) { a.hook = c },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			e := cfNew(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			mut(e.auth, cancel)
			r := pgread.CatalogOwner(e.source(t, nil, nil), e.store, cfClock)
			v, err := r(ctx, e.tx, e.w.key.Scope)
			e.refused(t, name, v, err)
			if e.srcN != 1 || e.auth.calls != 1 {
				t.Fatalf("source=%d authorize=%d, want one each", e.srcN, e.auth.calls)
			}
			if e.auth.acts[0] != catalog.ReadSubscription || e.auth.ids[0] != upSub {
				t.Errorf("authorized %v for %q, want the requested subscription read", e.auth.acts[0], e.auth.ids[0])
			}
			if len(e.d.sqls) != 0 {
				t.Errorf("SQL ran before authorization succeeded: %d", len(e.d.sqls))
			}
		})
	}
}

func TestCatalogOwnerCatalogFailureIsUntrustedAndCallerOwnsTx(t *testing.T) {
	cases := map[string][]upStep{
		"sql error":       {{queryErr: errors.New("boom")}},
		"missing catalog": {{cols: []string{"c"}}}, // no rows
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			e := cfNew(t, steps...)
			r := pgread.CatalogOwner(e.source(t, nil, nil), e.store, cfClock)
			v, err := r(context.Background(), e.tx, e.w.key.Scope)
			e.refused(t, name, v, err)
			if e.srcN != 1 || e.auth.calls != 1 {
				t.Fatalf("source=%d authorize=%d, want one each", e.srcN, e.auth.calls)
			}
			// The catalog lookup ran in the caller's transaction, which is
			// still open and the caller's to end.
			if len(e.d.sqls) == 0 {
				t.Fatal("catalog lookup did not use the caller's tx")
			}
			if err := e.tx.Rollback(); err != nil {
				t.Fatalf("caller tx not usable: %v", err)
			}
		})
	}
}
