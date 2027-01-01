package catalog_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
)

// Synthetic values only; assertions never print them.
const (
	bndOwner = "018f3b5e-7c1a-7d2b-8e3f-0123456789b1"
	bndTgt   = "018f3b5e-7c1a-7d2b-8e3f-0123456789b2"
	bndKey   = "018f3b5e-7c1a-7d2b-8e3f-0123456789b3"
	bndSeg   = "synthetic-bound-seg-1"
	bndLeak  = "BOUND-DSN-LEAK"
)

type bndConn struct{ n int }

func (c *bndConn) Connect(context.Context) (driver.Conn, error) {
	c.n++
	return nil, errors.New(bndLeak)
}
func (c *bndConn) Driver() driver.Driver { return bndDrv{} }

type bndDrv struct{}

func (bndDrv) Open(string) (driver.Conn, error) { return nil, errors.New(bndLeak) }

func bndDB(t *testing.T) (*sql.DB, *bndConn) {
	t.Helper()
	c := &bndConn{}
	db := sql.OpenDB(c)
	t.Cleanup(func() { _ = db.Close() })
	return db, c
}

type bndAuth struct {
	calls   int
	actions []catalog.Action
	ids     []string
	scope   catalog.Scope
	err     error
	hook    func()
}

func (p *bndAuth) fn() catalog.Authorize {
	return func(_ context.Context, a catalog.Action, id string) (catalog.Scope, error) {
		p.calls++
		p.actions = append(p.actions, a)
		p.ids = append(p.ids, id)
		if p.hook != nil {
			p.hook()
		}
		return p.scope, p.err
	}
}

func bndAllow() *bndAuth {
	return &bndAuth{scope: catalog.Scope{OwnerID: bndOwner, TargetID: bndTgt}}
}

func bndInitial(t *testing.T) bearer.Initial {
	t.Helper()
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(0x20 + i)
	}
	a, err := bearer.New(k, "", func(context.Context, bearer.Digest) (bearer.Record, bool, error) {
		t.Error("lookup must not be used for registration")
		return bearer.Record{}, false, nil
	})
	if err != nil {
		t.Fatal("authenticator")
	}
	in, err := a.PrepareInitial(bndSeg)
	if err != nil {
		t.Fatal("prepare")
	}
	if _, ok := in.Digest(); !ok {
		t.Fatal("prepared initial invalid")
	}
	return in
}

func bndReq() catalog.Request { return catalog.Request{DisplayName: "plan"} }

func bndFail(t *testing.T, in bearer.Initial, r catalog.Receipt, replay bool, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if r != (catalog.Receipt{}) || replay {
		t.Fatal("non-zero payload on error")
	}
	d, _ := in.Digest()
	for _, s := range []string{bndLeak, hex.EncodeToString(d[:]), bndSeg} {
		if strings.Contains(err.Error(), s) {
			t.Fatal("error leaks detail")
		}
	}
}

func TestBoundActionIsDistinctCapability(t *testing.T) {
	if catalog.CreateBoundSubscription != "SUBSCRIPTION_CREATE_BOUND" {
		t.Fatal("bound action constant changed")
	}
	if catalog.CreateBoundSubscription == catalog.CreateSubscription ||
		catalog.CreateBoundSubscription == catalog.ReadSubscription {
		t.Fatal("bound action must be distinct")
	}
	if catalog.CreateSubscription != "SUBSCRIPTION_CREATE" {
		t.Fatal("plain action changed")
	}
}

func TestBoundInvalidInitialRejectedBeforeAuthorizationAndDB(t *testing.T) {
	db, c := bndDB(t)
	p := bndAllow()
	s := catalog.New(db, p.fn())
	var zero bearer.Initial
	r, rep, err := s.CreateWithBearer(context.Background(), bndKey, bndReq(), zero)
	bndFail(t, zero, r, rep, err, catalog.ErrInvalid)
	if p.calls != 0 || c.n != 0 {
		t.Fatalf("authorization=%d db=%d before invalid initial rejection", p.calls, c.n)
	}
}

func TestBoundInvalidInputRejectedBeforeAuthorizationAndDB(t *testing.T) {
	cases := map[string]struct {
		key string
		req catalog.Request
	}{
		"empty key":  {"", bndReq()},
		"bad key":    {"nope", bndReq()},
		"upper key":  {strings.ToUpper(bndKey), bndReq()},
		"empty name": {bndKey, catalog.Request{}},
		"bad utf8":   {bndKey, catalog.Request{DisplayName: "a\xffb"}},
		"bad quota":  {bndKey, catalog.Request{DisplayName: "n", QuotaBytes: "01"}},
	}
	in := bndInitial(t)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db, c := bndDB(t)
			p := bndAllow()
			s := catalog.New(db, p.fn())
			r, rep, err := s.CreateWithBearer(context.Background(), tc.key, tc.req, in)
			bndFail(t, in, r, rep, err, catalog.ErrInvalid)
			if p.calls != 0 || c.n != 0 {
				t.Fatal("authorization or db touched on invalid input")
			}
		})
	}
}

func TestBoundNilReceiverNilDBNilAndCanceledContext(t *testing.T) {
	in := bndInitial(t)
	var ns *catalog.Store
	r, rep, err := ns.CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)

	p := bndAllow()
	r, rep, err = catalog.New(nil, p.fn()).CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)

	db, c := bndDB(t)
	s := catalog.New(db, p.fn())
	//lint:ignore SA1012 deliberately nil
	r, rep, err = s.CreateWithBearer(nil, bndKey, bndReq(), in) //nolint:staticcheck
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, rep, err = s.CreateWithBearer(ctx, bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)
	if p.calls != 0 || c.n != 0 {
		t.Fatalf("authorization=%d db=%d with unusable context", p.calls, c.n)
	}
}

func TestBoundDeniedBeforeDB(t *testing.T) {
	in := bndInitial(t)
	bad := []catalog.Scope{
		{}, {OwnerID: bndOwner}, {TargetID: bndTgt},
		{OwnerID: "not-a-uuid", TargetID: bndTgt},
		{OwnerID: bndOwner, TargetID: strings.ToUpper(bndTgt)},
	}
	for _, sc := range bad {
		db, c := bndDB(t)
		p := &bndAuth{scope: sc}
		r, rep, err := catalog.New(db, p.fn()).CreateWithBearer(context.Background(), bndKey, bndReq(), in)
		bndFail(t, in, r, rep, err, catalog.ErrDenied)
		if c.n != 0 {
			t.Fatal("db touched with malformed scope")
		}
	}
	// Authorizer error, even with a scope, and nil authorizer.
	for i := 1; i <= 3; i++ { // every retry with the same key is authorized again
		db, c := bndDB(t)
		p := bndAllow()
		p.err = errors.New(bndLeak + " expired")
		s := catalog.New(db, p.fn())
		for j := 1; j <= i; j++ {
			r, rep, err := s.CreateWithBearer(context.Background(), bndKey, bndReq(), in)
			bndFail(t, in, r, rep, err, catalog.ErrDenied)
		}
		if p.calls != i || c.n != 0 {
			t.Fatalf("calls=%d db=%d", p.calls, c.n)
		}
	}
	db, c := bndDB(t)
	r, rep, err := catalog.New(db, nil).CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrDenied)
	if c.n != 0 {
		t.Fatal("db touched with nil authorizer")
	}
	// A closed pool still denies first.
	_ = db.Close()
	p := &bndAuth{err: errors.New("denied")}
	r, rep, err = catalog.New(db, p.fn()).CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrDenied)
}

func TestBoundAuthorizesOnceWithBoundActionAndEmptyID(t *testing.T) {
	in := bndInitial(t)
	db, c := bndDB(t)
	p := bndAllow()
	r, rep, err := catalog.New(db, p.fn()).CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable) // failing driver after authorization
	if p.calls != 1 {
		t.Fatalf("authorization calls = %d, want exactly one", p.calls)
	}
	if p.actions[0] != catalog.CreateBoundSubscription || p.ids[0] != "" {
		t.Fatal("bound create must authorize the bound action with an empty id")
	}
	if p.actions[0] == catalog.CreateSubscription {
		t.Fatal("bound create must not fall back to the plain action")
	}
	if c.n == 0 {
		t.Fatal("expected the failing driver to be reached after authorization")
	}
	// Plain Create keeps its own action.
	p2 := bndAllow()
	_, _, _ = catalog.New(db, p2.fn()).Create(context.Background(), bndKey, bndReq())
	if p2.calls != 1 || p2.actions[0] != catalog.CreateSubscription {
		t.Fatal("plain Create authorization changed")
	}
}

func TestBoundCancelDuringAuthorizationIsUnavailable(t *testing.T) {
	in := bndInitial(t)
	db, c := bndDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	p := bndAllow()
	p.hook = cancel
	r, rep, err := catalog.New(db, p.fn()).CreateWithBearer(ctx, bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)
	if p.calls != 1 || c.n != 0 {
		t.Fatalf("calls=%d db=%d after cancellation", p.calls, c.n)
	}
}

func TestBoundFailingAndClosedDBUnavailableWithoutLeak(t *testing.T) {
	in := bndInitial(t)
	db, _ := bndDB(t)
	p := bndAllow()
	s := catalog.New(db, p.fn())
	r, rep, err := s.CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)
	_ = db.Close()
	r, rep, err = s.CreateWithBearer(context.Background(), bndKey, bndReq(), in)
	bndFail(t, in, r, rep, err, catalog.ErrUnavailable)
	if p.calls != 2 {
		t.Fatalf("calls = %d, want one per request", p.calls)
	}
}
