package catalog_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
)

const (
	owner    = "018f3b5e-7c1a-7d2b-8e3f-0123456789ab"
	target   = "018f3b5e-7c1a-7d2b-8e3f-0123456789ac"
	subID    = "018f3b5e-7c1a-7d2b-8e3f-0123456789ad"
	key      = "018f3b5e-7c1a-7d2b-8e3f-0123456789ae"
	leakWord = "SECRET-DSN-LEAK"
)

// failConnector counts connection attempts and always fails with a sensitive message.
type failConnector struct{ n int }

func (c *failConnector) Connect(context.Context) (driver.Conn, error) {
	c.n++
	return nil, errors.New(leakWord)
}
func (c *failConnector) Driver() driver.Driver { return failDriver{} }

type failDriver struct{}

func (failDriver) Open(string) (driver.Conn, error) { return nil, errors.New(leakWord) }

func newDB(t *testing.T) (*sql.DB, *failConnector) {
	t.Helper()
	c := &failConnector{}
	db := sql.OpenDB(c)
	t.Cleanup(func() { _ = db.Close() })
	return db, c
}

type authProbe struct {
	calls   int
	actions []catalog.Action
	ids     []string
	scope   catalog.Scope
	err     error
	hook    func()
}

func (p *authProbe) fn() catalog.Authorize {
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

func allow() *authProbe { return &authProbe{scope: catalog.Scope{OwnerID: owner, TargetID: target}} }

func validReq() catalog.Request { return catalog.Request{DisplayName: "plan"} }

func noLeak(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), leakWord) {
		t.Fatalf("error leaks underlying detail: %q", err)
	}
}

func checkCreateFail(t *testing.T, r catalog.Receipt, replay bool, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if r != (catalog.Receipt{}) || replay {
		t.Fatalf("non-zero payload on error: %+v %v", r, replay)
	}
	noLeak(t, err)
}

func checkGetFail(t *testing.T, s catalog.Snapshot, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if s.ExpiresAt != nil || s != (catalog.Snapshot{}) {
		t.Fatalf("non-zero snapshot on error: %+v", s)
	}
	noLeak(t, err)
}

func TestSentinelsDistinct(t *testing.T) {
	all := []error{catalog.ErrDenied, catalog.ErrInvalid, catalog.ErrNotFound, catalog.ErrIdempotencyConflict, catalog.ErrUnavailable}
	for i, a := range all {
		if a == nil {
			t.Fatal("nil sentinel")
		}
		for j, b := range all {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinels %d and %d alias", i, j)
			}
		}
	}
}

func TestNilReceiverAndNilDB(t *testing.T) {
	var s *catalog.Store
	r, rep, err := s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	sn, err := s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrUnavailable)

	p := allow()
	s = catalog.New(nil, p.fn())
	r, rep, err = s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	sn, err = s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrUnavailable)
}

func TestNilAndCanceledContext(t *testing.T) {
	db, c := newDB(t)
	p := allow()
	s := catalog.New(db, p.fn())
	//lint:ignore SA1012 deliberately nil
	r, rep, err := s.Create(nil, key, validReq()) //nolint:staticcheck
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	//lint:ignore SA1012 deliberately nil
	sn, err := s.Get(nil, subID) //nolint:staticcheck
	checkGetFail(t, sn, err, catalog.ErrUnavailable)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, rep, err = s.Create(ctx, key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	sn, err = s.Get(ctx, subID)
	checkGetFail(t, sn, err, catalog.ErrUnavailable)
	if c.n != 0 {
		t.Fatalf("db touched %d times", c.n)
	}
}

func TestNilAuthorizerDenied(t *testing.T) {
	db, c := newDB(t)
	s := catalog.New(db, nil)
	r, rep, err := s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrDenied)
	sn, err := s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrDenied)
	if c.n != 0 {
		t.Fatalf("db touched before authorization: %d", c.n)
	}
}

func TestAuthorizationFailureDeniesBeforeDB(t *testing.T) {
	db, c := newDB(t)
	p := &authProbe{err: errors.New(leakWord + " credentials expired")}
	s := catalog.New(db, p.fn())
	for i := 1; i <= 3; i++ { // retries with the same key are authorized every time
		r, rep, err := s.Create(context.Background(), key, validReq())
		checkCreateFail(t, r, rep, err, catalog.ErrDenied)
		if p.calls != 2*i-1 {
			t.Fatalf("calls = %d", p.calls)
		}
		sn, err := s.Get(context.Background(), subID)
		checkGetFail(t, sn, err, catalog.ErrDenied)
	}
	if c.n != 0 {
		t.Fatalf("db touched: %d", c.n)
	}
}

func TestAuthorizerErrorWithScopeStillDenied(t *testing.T) {
	db, c := newDB(t)
	p := allow()
	p.err = errors.New("no")
	s := catalog.New(db, p.fn())
	r, rep, err := s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrDenied)
	if c.n != 0 {
		t.Fatal("db touched")
	}
}

func TestMalformedScopeDenied(t *testing.T) {
	bad := []catalog.Scope{
		{},
		{OwnerID: owner},
		{TargetID: target},
		{OwnerID: "not-a-uuid", TargetID: target},
		{OwnerID: owner, TargetID: "not-a-uuid"},
		{OwnerID: strings.ToUpper(owner), TargetID: target},
		{OwnerID: owner, TargetID: strings.ToUpper(target)},
		{OwnerID: owner + "\x00", TargetID: target},
		{OwnerID: " " + owner, TargetID: target},
	}
	for _, sc := range bad {
		db, c := newDB(t)
		p := &authProbe{scope: sc}
		s := catalog.New(db, p.fn())
		r, rep, err := s.Create(context.Background(), key, validReq())
		checkCreateFail(t, r, rep, err, catalog.ErrDenied)
		sn, err := s.Get(context.Background(), subID)
		checkGetFail(t, sn, err, catalog.ErrDenied)
		if c.n != 0 {
			t.Fatalf("scope %+v: db touched", sc)
		}
	}
}

func TestAuthorizerReceivesActionAndID(t *testing.T) {
	db, _ := newDB(t)
	p := allow()
	s := catalog.New(db, p.fn())
	_, _, _ = s.Create(context.Background(), key, validReq())
	_, _ = s.Get(context.Background(), subID)
	if p.calls != 2 {
		t.Fatalf("calls = %d, want exactly one per request", p.calls)
	}
	if p.actions[0] != catalog.CreateSubscription || p.ids[0] != "" {
		t.Fatalf("create auth = %q %q", p.actions[0], p.ids[0])
	}
	if p.actions[1] != catalog.ReadSubscription || p.ids[1] != subID {
		t.Fatalf("read auth = %q %q", p.actions[1], p.ids[1])
	}
	if catalog.CreateSubscription != "SUBSCRIPTION_CREATE" || catalog.ReadSubscription != "SUBSCRIPTION_READ" {
		t.Fatal("action constants changed")
	}
}

func TestInvalidInputRejectedBeforeDB(t *testing.T) {
	ts := func(y int) *time.Time { v := time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC); return &v }
	cases := map[string]struct {
		key string
		req catalog.Request
	}{
		"empty key":      {"", validReq()},
		"bad key":        {"nope", validReq()},
		"upper key":      {strings.ToUpper(key), validReq()},
		"version 0 key":  {"018f3b5e-7c1a-0d2b-8e3f-0123456789ae", validReq()},
		"version 9 key":  {"018f3b5e-7c1a-9d2b-8e3f-0123456789ae", validReq()},
		"bad variant":    {"018f3b5e-7c1a-7d2b-4e3f-0123456789ae", validReq()},
		"empty name":     {key, catalog.Request{}},
		"bad utf8":       {key, catalog.Request{DisplayName: "a\xffb"}},
		"nul name":       {key, catalog.Request{DisplayName: "a\x00b"}},
		"leading zero":   {key, catalog.Request{DisplayName: "n", QuotaBytes: "01"}},
		"negative":       {key, catalog.Request{DisplayName: "n", QuotaBytes: "-1"}},
		"plus":           {key, catalog.Request{DisplayName: "n", QuotaBytes: "+1"}},
		"space":          {key, catalog.Request{DisplayName: "n", QuotaBytes: " 1"}},
		"not digits":     {key, catalog.Request{DisplayName: "n", QuotaBytes: "1e3"}},
		"above max":      {key, catalog.Request{DisplayName: "n", QuotaBytes: "9223372036854775808"}},
		"huge":           {key, catalog.Request{DisplayName: "n", QuotaBytes: strings.Repeat("9", 40)}},
		"expiry 1969":    {key, catalog.Request{DisplayName: "n", ExpiresAt: ts(1969)}},
		"expiry 10000":   {key, catalog.Request{DisplayName: "n", ExpiresAt: ts(10000)}},
		"zero time":      {key, catalog.Request{DisplayName: "n", ExpiresAt: &time.Time{}}},
		"expiry pre-era": {key, catalog.Request{DisplayName: "n", ExpiresAt: func() *time.Time { v := time.Unix(-1, 999999999); return &v }()}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db, c := newDB(t)
			s := catalog.New(db, allow().fn())
			r, rep, err := s.Create(context.Background(), tc.key, tc.req)
			checkCreateFail(t, r, rep, err, catalog.ErrInvalid)
			if c.n != 0 {
				t.Fatal("db touched on invalid input")
			}
		})
	}
	// Zone-shifted expiry outside the UTC range is judged after UTC normalization.
	zone := time.FixedZone("x", 14*3600)
	edge := time.Date(1970, 1, 1, 5, 0, 0, 0, zone) // 1969-12-31T15:00Z
	db, c := newDB(t)
	s := catalog.New(db, allow().fn())
	r, rep, err := s.Create(context.Background(), key, catalog.Request{DisplayName: "n", ExpiresAt: &edge})
	checkCreateFail(t, r, rep, err, catalog.ErrInvalid)
	if c.n != 0 {
		t.Fatal("db touched")
	}
}

func TestInvalidSubscriptionID(t *testing.T) {
	for _, id := range []string{"", "x", strings.ToUpper(subID), subID + "0", "018f3b5e-7c1a-0d2b-8e3f-0123456789ad", "018f3b5e-7c1a-7d2b-0e3f-0123456789ad", "018f3b5e-7c1a-7d2b-8e3f-0123456789a\x00"} {
		db, c := newDB(t)
		s := catalog.New(db, allow().fn())
		sn, err := s.Get(context.Background(), id)
		checkGetFail(t, sn, err, catalog.ErrInvalid)
		if c.n != 0 {
			t.Fatalf("id %q: db touched", id)
		}
	}
}

func TestCancelDuringAuthorizationIsUnavailable(t *testing.T) {
	db, c := newDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	p := allow()
	p.hook = cancel
	s := catalog.New(db, p.fn())
	r, rep, err := s.Create(ctx, key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	ctx, cancel = context.WithCancel(context.Background())
	p.hook = cancel
	sn, err := s.Get(ctx, subID)
	checkGetFail(t, sn, err, catalog.ErrUnavailable)
	if c.n != 0 {
		t.Fatal("db touched after cancellation")
	}
}

func TestClosedAndFailingDBUnavailable(t *testing.T) {
	db, c := newDB(t)
	p := allow()
	s := catalog.New(db, p.fn())
	r, rep, err := s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	sn, err := s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrUnavailable)
	if c.n == 0 {
		t.Fatal("expected the failing driver to be used")
	}
	if p.calls != 2 {
		t.Fatalf("auth calls = %d", p.calls)
	}

	_ = db.Close()
	r, rep, err = s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrUnavailable)
	sn, err = s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrUnavailable)
}

func TestClosedDBStillDeniesFirst(t *testing.T) {
	db, _ := newDB(t)
	_ = db.Close()
	p := &authProbe{err: errors.New("denied")}
	s := catalog.New(db, p.fn())
	r, rep, err := s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrDenied)
	sn, err := s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrDenied)
}

func TestScopeNotReusedBetweenRequests(t *testing.T) {
	db, c := newDB(t)
	p := allow()
	s := catalog.New(db, p.fn())
	_, _, _ = s.Create(context.Background(), key, validReq())
	p.err = errors.New("withdrawn")
	r, rep, err := s.Create(context.Background(), key, validReq())
	checkCreateFail(t, r, rep, err, catalog.ErrDenied)
	before := c.n
	sn, err := s.Get(context.Background(), subID)
	checkGetFail(t, sn, err, catalog.ErrDenied)
	if c.n != before {
		t.Fatal("db touched after authorization withdrawn")
	}
}
