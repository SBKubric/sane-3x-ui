//go:build fleet_descriptor_handoff && fleet_publication_pg

// Catalog creation and lookup against a real PostgreSQL fixture provided by
// newCatalogLab (an empty, bootstrapped, disposable database). Every value is
// synthetic. Failures print fixed step names only: never stored values,
// identifiers, credentials or database error text.
package descriptorhandoff_test

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
)

const (
	catOwnerA   = "c0a00000-0000-4000-8000-00000000000a"
	catOwnerB   = "c0a00000-0000-4000-8000-00000000000b"
	catTargetA  = "c0b00000-0000-4000-8000-00000000000a"
	catTargetB  = "c0b00000-0000-4000-8000-00000000000b"
	catMissing  = "c0c00000-0000-4000-8000-0000000000ff"
	catDenyText = "withdrawn-fixture-text"
)

var catUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func catKey(n int) string { return fmt.Sprintf("c0d00000-0000-4000-8000-%012d", n) }

// catAuth is the injected, independently controlled authorization callback.
// It returns its scope even together with an error: the store must ignore it.
type catAuth struct {
	mu    sync.Mutex
	scope catalog.Scope
	err   error
	acts  []catalog.Action
	ids   []string
}

func (a *catAuth) fn(_ context.Context, act catalog.Action, id string) (catalog.Scope, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acts, a.ids = append(a.acts, act), append(a.ids, id)
	return a.scope, a.err
}

func (a *catAuth) set(s catalog.Scope, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scope, a.err = s, err
}

func (a *catAuth) n() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.acts)
}

func (a *catAuth) last() (catalog.Action, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acts[len(a.acts)-1], a.ids[len(a.ids)-1]
}

type catCounts struct{ op, acct, sub, ledger, audit, outbox int }

type catWant struct {
	name, quota string
	exp         *time.Time
}

type catRes struct {
	rc       catalog.Receipt
	replayed bool
	err      error
}

type catLab struct {
	t     *testing.T
	l     *pgLab
	ctx   context.Context
	leaks []string
}

func catNS(t time.Time) string {
	u := t.UTC()
	n := new(big.Int).Mul(big.NewInt(u.Unix()), big.NewInt(1_000_000_000))
	return n.Add(n, big.NewInt(int64(u.Nanosecond()))).String()
}

func (c *catLab) secret(s ...string) { c.leaks = append(c.leaks, s...) }

func (c *catLab) exec(step, q string, args ...any) {
	c.t.Helper()
	_, err := c.l.db.ExecContext(c.ctx, q, args...)
	pgMust(c.t, err, step)
}

func (c *catLab) counts() catCounts {
	c.t.Helper()
	var n catCounts
	pgMust(c.t, c.l.db.QueryRowContext(c.ctx, `SELECT
 (SELECT count(*) FROM fleet_core.operation WHERE kind = 'SUBSCRIPTION_CREATE'),
 (SELECT count(*) FROM fleet_core.account), (SELECT count(*) FROM fleet_core.subscription),
 (SELECT count(*) FROM fleet_accounting.ledger),
 (SELECT count(*) FROM fleet_core.audit), (SELECT count(*) FROM fleet_core.outbox)`).
		Scan(&n.op, &n.acct, &n.sub, &n.ledger, &n.audit, &n.outbox), "counts")
	return n
}

func (c *catLab) plus(n catCounts, k int) catCounts {
	return catCounts{n.op + k, n.acct + k, n.sub + k, n.ledger + k, n.audit + k, n.outbox + k}
}

func (c *catLab) same(step string, want catCounts) {
	c.t.Helper()
	if c.counts() != want {
		c.t.Fatal("row counts differ: " + step)
	}
}

func (c *catLab) clean(step string, err error) {
	c.t.Helper()
	msg := err.Error()
	for _, s := range c.leaks {
		if s != "" && strings.Contains(msg, s) {
			c.t.Fatal("an error disclosed a value: " + step)
		}
	}
}

func (c *catLab) refuses(step string, r catRes, want error) {
	c.t.Helper()
	if !errors.Is(r.err, want) {
		c.t.Fatal("unexpected error: " + step)
	}
	if r.rc != (catalog.Receipt{}) || r.replayed {
		c.t.Fatal("a failure carried a payload: " + step)
	}
	c.clean(step, r.err)
}

func (c *catLab) refusesGet(step string, s catalog.Snapshot, err, want error) {
	c.t.Helper()
	if !errors.Is(err, want) || !reflect.DeepEqual(s, catalog.Snapshot{}) {
		c.t.Fatal("unexpected lookup failure: " + step)
	}
	c.clean(step, err)
}

// create calls the store and requires exactly one authorization callback for
// the creation action with an empty third argument.
func (c *catLab) create(a *catAuth, key string, r catalog.Request) catRes {
	c.t.Helper()
	before := a.n()
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	defer cancel()
	rc, replayed, err := catalog.New(c.l.db, a.fn).Create(ctx, key, r)
	if a.n() != before+1 {
		c.t.Fatal("authorization must run exactly once per create")
	}
	if act, id := a.last(); act != catalog.CreateSubscription || id != "" {
		c.t.Fatal("unexpected authorization arguments for create")
	}
	return catRes{rc, replayed, err}
}

func (c *catLab) get(a *catAuth, id string) (catalog.Snapshot, error) {
	c.t.Helper()
	before := a.n()
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	defer cancel()
	s, err := catalog.New(c.l.db, a.fn).Get(ctx, id)
	if a.n() != before+1 {
		c.t.Fatal("authorization must run exactly once per lookup")
	}
	if act, got := a.last(); act != catalog.ReadSubscription || got != id {
		c.t.Fatal("unexpected authorization arguments for lookup")
	}
	return s, err
}

// ok requires a successful create with the wanted replay flag and fresh-looking IDs.
func (c *catLab) ok(a *catAuth, key string, r catalog.Request, replayed bool) catalog.Receipt {
	c.t.Helper()
	res := c.create(a, key, r)
	if res.err != nil || res.replayed != replayed {
		c.t.Fatal("create did not succeed as expected")
	}
	ids := map[string]bool{}
	for _, id := range []string{res.rc.OperationID, res.rc.AccountID, res.rc.SubscriptionID} {
		if !catUUID.MatchString(id) || ids[id] {
			c.t.Fatal("receipt identifiers must be distinct canonical UUIDs")
		}
		ids[id] = true
	}
	c.secret(res.rc.OperationID, res.rc.AccountID, res.rc.SubscriptionID)
	return res.rc
}

// wantRows independently reads every row one creation produced.
func (c *catLab) wantRows(rc catalog.Receipt, sc catalog.Scope, key string, w catWant, spent int64) {
	c.t.Helper()
	var (
		opOwner, opTarget, opKey, phase, status, resSub string
		opRev                                           int64
		accID, accOwner, accName, accState              string
		accRev                                          int64
		subAcc, subOwner                                string
		subRev, subEpoch                                int64
		subQuota, lQuota                                sql.NullInt64
		subExp                                          sql.NullString
		enabled, revoked                                bool
		lEpoch, lSpent, lRes, lQuar                     int64
		nAudit, nOutbox                                 int
		actor, aPhase, aStatus                          string
		aRev                                            int64
	)
	pgMust(c.t, c.l.db.QueryRowContext(c.ctx, `SELECT o.owner_id::text, o.target_id::text, o.idempotency_key::text, o.revision, o.phase, o.status,
 o.result_subscription_id::text, a.id::text, a.owner_id::text, a.display_name, a.state, a.revision,
 s.account_id::text, s.owner_id::text, s.revision, s.epoch, s.quota_bytes, s.expires_at_ns::text, s.enabled, s.revoked,
 l.epoch, l.quota, l.spent, l.reserved, l.quarantined,
 (SELECT count(*) FROM fleet_core.audit WHERE operation_id = o.id),
 (SELECT count(*) FROM fleet_core.outbox WHERE operation_id = o.id),
 u.actor_id::text, u.phase, u.status, u.revision
FROM fleet_core.operation o
JOIN fleet_core.subscription s ON s.id = o.result_subscription_id
JOIN fleet_core.account a ON a.id = s.account_id
JOIN fleet_accounting.ledger l ON l.subscription_id = s.id
JOIN fleet_core.audit u ON u.operation_id = o.id
WHERE o.id = $1`, rc.OperationID).Scan(&opOwner, &opTarget, &opKey, &opRev, &phase, &status, &resSub,
		&accID, &accOwner, &accName, &accState, &accRev, &subAcc, &subOwner, &subRev, &subEpoch, &subQuota, &subExp,
		&enabled, &revoked, &lEpoch, &lQuota, &lSpent, &lRes, &lQuar, &nAudit, &nOutbox, &actor, &aPhase, &aStatus, &aRev), "read rows")
	var wq sql.NullInt64
	if w.quota != "" {
		v, err := strconv.ParseInt(w.quota, 10, 64)
		pgMust(c.t, err, "parse quota")
		wq = sql.NullInt64{Int64: v, Valid: true}
	}
	var we sql.NullString
	if w.exp != nil {
		we = sql.NullString{String: catNS(*w.exp), Valid: true}
	}
	if opOwner != sc.OwnerID || opTarget != sc.TargetID || opKey != key || opRev != 1 || phase != "COMMITTED" ||
		status != "SUCCEEDED" || resSub != rc.SubscriptionID {
		c.t.Fatal("the stored operation differs from the request")
	}
	if accID != rc.AccountID || accOwner != sc.OwnerID || accName != w.name || accState != "ACTIVE" || accRev != 1 {
		c.t.Fatal("the stored account differs from the request")
	}
	if subAcc != rc.AccountID || subOwner != sc.OwnerID || subRev != 1 || subEpoch != 1 || subQuota != wq || subExp != we ||
		!enabled || revoked {
		c.t.Fatal("the stored subscription differs from the request")
	}
	if lEpoch != 1 || lQuota != wq || lSpent != spent || lRes != 0 || lQuar != 0 {
		c.t.Fatal("the stored ledger differs from the request")
	}
	if nAudit != 1 || nOutbox != 1 || actor != sc.OwnerID || aPhase != "COMMITTED" || aStatus != "SUCCEEDED" || aRev != 1 {
		c.t.Fatal("expected exactly one owner audit and one outbox row")
	}
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b) && a.Location() == time.UTC && a.Nanosecond() == b.Nanosecond()
}

func (c *catLab) wantSnap(s catalog.Snapshot, rc catalog.Receipt, w catWant, rev int64, active, enabled, revoked bool) {
	c.t.Helper()
	if s.Receipt != rc || s.DisplayName != w.name || s.QuotaBytes != w.quota || !sameTime(s.ExpiresAt, w.exp) ||
		s.AccountRevision != rev || s.Revision != rev || s.Epoch != 1 || s.Active != active || s.Enabled != enabled || s.Revoked != revoked {
		c.t.Fatal("the snapshot differs from the stored catalog")
	}
}

type catFault struct{ up, down []string }

// faulty runs one injected failure: nothing is left behind and the same key
// then succeeds as a fresh creation.
func (c *catLab) faulty(a *catAuth, f catFault, key string, r catalog.Request, w catWant) {
	t := c.t
	t.Helper()
	before := c.counts()
	down := func() {
		for _, q := range f.down {
			_, _ = c.l.db.ExecContext(c.ctx, q)
		}
	}
	t.Cleanup(down)
	for _, q := range f.up {
		c.exec("create fault fixture", q)
	}
	c.refuses("injected failure", c.create(a, key, r), catalog.ErrUnavailable)
	c.same("injected failure", before)
	down()
	var left int
	pgMust(t, c.l.db.QueryRowContext(c.ctx, `SELECT (SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'fixture_cat%')
 + (SELECT count(*) FROM pg_proc WHERE proname LIKE 'fixture_cat%')`).Scan(&left), "fixture removal")
	if left != 0 {
		t.Fatal("a fault fixture was not removed")
	}
	rc := c.ok(a, key, r, false)
	c.same("retry", c.plus(before, 1))
	c.wantRows(rc, a.scope, key, w, 0)
}

// contend runs two creations at once, both held at their first write by a
// table lock (observed in pg_locks) and then released together.
func (c *catLab) contend(fns [2]func(context.Context) catRes) [2]catRes {
	t, l := c.t, c.l
	t.Helper()
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer l.db.SetMaxOpenConns(2)
	l.db.SetMaxOpenConns(4) // lock holder + two writers + observer
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	before := c.counts()
	lock, err := l.db.BeginTx(ctx, nil)
	pgMust(t, err, "lock transaction")
	defer func() { _ = lock.Rollback() }()
	_, err = lock.ExecContext(ctx, `LOCK TABLE fleet_core.operation IN SHARE MODE`)
	pgMust(t, err, "table lock")

	type result struct {
		i int
		r catRes
	}
	results := make(chan result, 2)
	for i, f := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- result{i, f(ctx)}
		}()
	}
	const blocked = `SELECT count(*) FROM pg_locks WHERE locktype = 'relation'
 AND relation = 'fleet_core.operation'::regclass AND mode = 'RowExclusiveLock' AND NOT granted`
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var n int
		pgMust(t, l.db.QueryRowContext(ctx, blocked).Scan(&n), "observe blocked writers")
		if n > 2 {
			t.Fatal("more blocked writers than started")
		}
		if n == 2 {
			break
		}
		select {
		case <-results:
			t.Fatal("a writer finished while the table was locked")
		case <-ctx.Done():
			t.Fatal("the writers never blocked on their first write")
		case <-tick.C:
		}
	}
	select {
	case <-results:
		t.Fatal("a writer finished while the table was locked")
	default:
	}
	if c.counts() != before {
		t.Fatal("rows appeared while the table was locked")
	}
	pgMust(t, lock.Rollback(), "unlock")
	var out [2]catRes
	for range 2 {
		select {
		case r := <-results:
			out[r.i] = r.r
		case <-ctx.Done():
			t.Fatal("the contending writers did not finish")
		}
	}
	return out
}

func TestCatalogCreate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	l := newCatalogLab(t, ctx)
	c := &catLab{t: t, l: l, ctx: ctx}
	c.secret(catOwnerA, catOwnerB, catTargetA, catTargetB, catMissing, catDenyText, "fleet_core", "fleet_accounting",
		"fleet_publication", "fleet_finite", "pq:", "SQLSTATE", "postgres", "/var/run", "fixture")
	run := func(name string, f func(t *testing.T)) { t.Run(name, func(t *testing.T) { c.t = t; f(t) }) }

	scA := catalog.Scope{OwnerID: catOwnerA, TargetID: catTargetA}
	scTB := catalog.Scope{OwnerID: catOwnerA, TargetID: catTargetB}
	scOB := catalog.Scope{OwnerID: catOwnerB, TargetID: catTargetA}
	a := &catAuth{scope: scA}
	zone := func(h int) *time.Location { return time.FixedZone("fixture", h*3600+1800) }
	end := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	endLocal := end.In(zone(5))
	start := time.Date(1970, 1, 1, 0, 0, 0, 1, time.UTC)
	startLocal := start.In(zone(-3))
	if endLocal.Location() == time.UTC || catNS(endLocal) != "253402300799999999999" {
		t.Fatal("unexpected fixture instant")
	}
	if n := c.counts(); n != (catCounts{}) {
		t.Fatal("the catalog fixture must start empty")
	}

	run("valid_inputs_roundtrip_and_replay", func(t *testing.T) {
		for i, tc := range []struct {
			name string
			req  catalog.Request
			w    catWant
		}{
			{"defaults_unlimited", catalog.Request{DisplayName: "  Syn ü name  "}, catWant{name: "  Syn ü name  "}},
			{"finite_zero", catalog.Request{DisplayName: "zero", QuotaBytes: "0"}, catWant{name: "zero", quota: "0"}},
			{"max", catalog.Request{DisplayName: "max", QuotaBytes: "9223372036854775807"}, catWant{name: "max", quota: "9223372036854775807"}},
			{"year_9999_ns", catalog.Request{DisplayName: "end", QuotaBytes: "5", ExpiresAt: &endLocal},
				catWant{name: "end", quota: "5", exp: &end}},
			{"epoch_1970_ns", catalog.Request{DisplayName: "start", ExpiresAt: &startLocal}, catWant{name: "start", exp: &start}},
		} {
			key := catKey(1 + i)
			c.secret(key, tc.w.name)
			before := c.counts()
			rc := c.ok(a, key, tc.req, false)
			c.same(tc.name, c.plus(before, 1))
			c.wantRows(rc, scA, key, tc.w, 0)
			s, err := c.get(a, rc.SubscriptionID)
			pgMust(t, err, "get "+tc.name)
			c.wantSnap(s, rc, tc.w, 1, true, true, false)
			if again := c.ok(a, key, tc.req, true); again != rc {
				t.Fatal("a replay changed the receipt: " + tc.name)
			}
			c.same("replay "+tc.name, c.plus(before, 1))
			c.wantRows(rc, scA, key, tc.w, 0)
		}
	})

	run("replay_after_spending_and_current_reads", func(t *testing.T) {
		key, req := catKey(20), catalog.Request{DisplayName: "spender", QuotaBytes: "100", ExpiresAt: &endLocal}
		w := catWant{name: "spender", quota: "100", exp: &end}
		rc := c.ok(a, key, req, false)
		counts := c.counts()

		// Real spending through the accounting store: two issuers, each grant
		// (40 then 60) fully consumed in turn, against the created epoch 1.
		store := pgstore.New(l.db)
		at := time.Date(2026, time.December, 24, 11, 0, 0, 0, time.UTC)
		spend := func(n int, amount int64) {
			t.Helper()
			sub := rc.SubscriptionID
			is := accounting.Issuer{Chain: usageID(1, n), Node: usageID(2, n), Assignment: usageID(3, n), Generation: 1, Incarnation: usageID(4, n)}
			g, err := store.Claim(ctx, pgstore.ClaimScope{Issuer: is, Policy: accounting.Policy{Subscription: sub, Epoch: 1,
				Quota: accounting.Quota{Bytes: 100}, AllowClaims: true}},
				accounting.ClaimRequest{Subscription: sub, Epoch: 1, Key: usageID(5, n), Desired: uint64(amount)}, at)
			if err != nil || g.Pending || g.Grant.ID == "" || g.Grant.Amount != uint64(amount) {
				t.Fatal("expected a real granted claim")
			}
			const local = "fixture-catalog-local"
			b := pgstore.UsageBinding{Subscription: sub, Epochs: []uint64{1}}
			e := accounting.Event{Subscription: sub, Epoch: 1, Down: uint64(amount), ObservedAt: at, GrantID: g.Grant.ID,
				LocalCredential: local, Seq: 1}
			// The first send and its exact replay must both acknowledge seq 1.
			for range 2 {
				ack, err := store.ApplyUsage(ctx, pgstore.UsageScope{Issuer: is, Bindings: map[string]pgstore.UsageBinding{local: b}},
					accounting.Batch{Incarnation: is.Incarnation, FirstSeq: 1, Events: []accounting.Event{e}})
				if err != nil || ack != 1 {
					t.Fatal("unexpected usage acknowledgement")
				}
			}
		}
		spend(801, 40)
		if again := c.ok(a, key, req, true); again != rc {
			t.Fatal("the replay changed the receipt")
		}
		c.same("replay after spending", counts)
		c.wantRows(rc, scA, key, w, 40)
		s, err := c.get(a, rc.SubscriptionID)
		pgMust(t, err, "get after spending")
		c.wantSnap(s, rc, w, 1, true, true, false)

		// A current read sees later changes, even disabled and exhausted.
		spend(802, 60)
		if again := c.ok(a, key, req, true); again != rc {
			t.Fatal("the replay changed the receipt after exhaustion")
		}
		c.same("replay after exhaustion", counts)
		c.wantRows(rc, scA, key, w, 100)
		c.exec("disable", `UPDATE fleet_core.subscription SET enabled = false, revoked = true, revision = 2 WHERE id = $1`, rc.SubscriptionID)
		c.exec("retire", `UPDATE fleet_core.account SET state = 'RETIRED', revision = 2 WHERE id = $1`, rc.AccountID)
		s, err = c.get(a, rc.SubscriptionID)
		pgMust(t, err, "get changed")
		if s.Receipt != rc || s.Revision != 2 || s.AccountRevision != 2 || s.Active || s.Enabled || !s.Revoked || s.QuotaBytes != "100" {
			t.Fatal("the lookup did not show the current catalog")
		}
		c.exec("enable", `UPDATE fleet_core.subscription SET enabled = true, revoked = false, revision = 1 WHERE id = $1`, rc.SubscriptionID)
		c.exec("reactivate", `UPDATE fleet_core.account SET state = 'ACTIVE', revision = 1 WHERE id = $1`, rc.AccountID)

		// The original account keeps its real spend and stays readable; every
		// mismatch below uses separate fresh accounts with no usage or grants.
		s, err = c.get(a, rc.SubscriptionID)
		pgMust(t, err, "get original")
		c.wantSnap(s, rc, w, 1, true, true, false)
		var origSpent int64
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT spent FROM fleet_accounting.ledger WHERE subscription_id = $1`,
			rc.SubscriptionID).Scan(&origSpent), "read original spent")
		if origSpent != 100 {
			t.Fatal("the original account must keep its spend")
		}

		// Ledger disagreements are refused, never repaired or copied.
		mrc := c.ok(a, catKey(22), catalog.Request{DisplayName: "mismatch", QuotaBytes: "100"}, false)
		mw := catWant{name: "mismatch", quota: "100"}
		c.wantRows(mrc, scA, catKey(22), mw, 0)
		for _, m := range []struct{ step, bad, good string }{
			{"quota", `UPDATE fleet_accounting.ledger SET quota = 101 WHERE subscription_id = $1`, `UPDATE fleet_accounting.ledger SET quota = 100 WHERE subscription_id = $1`},
			{"ledger epoch", `UPDATE fleet_accounting.ledger SET epoch = 2 WHERE subscription_id = $1`, `UPDATE fleet_accounting.ledger SET epoch = 1 WHERE subscription_id = $1`},
			{"subscription epoch", `UPDATE fleet_core.subscription SET epoch = 2 WHERE id = $1`, `UPDATE fleet_core.subscription SET epoch = 1 WHERE id = $1`},
			{"unlimited ledger", `UPDATE fleet_accounting.ledger SET quota = NULL WHERE subscription_id = $1`, `UPDATE fleet_accounting.ledger SET quota = 100 WHERE subscription_id = $1`},
		} {
			c.exec("break "+m.step, m.bad, mrc.SubscriptionID)
			ms, err := c.get(a, mrc.SubscriptionID)
			c.refusesGet(m.step, ms, err, catalog.ErrUnavailable)
			c.exec("restore "+m.step, m.good, mrc.SubscriptionID)
			ms, err = c.get(a, mrc.SubscriptionID)
			pgMust(t, err, "get restored "+m.step)
			c.wantSnap(ms, mrc, mw, 1, true, true, false)
		}
		c.wantRows(mrc, scA, catKey(22), mw, 0)

		// A finite epoch cannot stand in for an unlimited subscription either.
		urc := c.ok(a, catKey(21), catalog.Request{DisplayName: "open"}, false)
		c.exec("mismatch unlimited", `UPDATE fleet_accounting.ledger SET quota = 200 WHERE subscription_id = $1`, urc.SubscriptionID)
		us, err := c.get(a, urc.SubscriptionID)
		c.refusesGet("unlimited with quota", us, err, catalog.ErrUnavailable)
		c.exec("restore unlimited", `UPDATE fleet_accounting.ledger SET quota = NULL WHERE subscription_id = $1`, urc.SubscriptionID)
		us, err = c.get(a, urc.SubscriptionID)
		pgMust(t, err, "get unlimited")
		c.wantSnap(us, urc, catWant{name: "open"}, 1, true, true, false)

		// Independently, the original account still shows its spend.
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT spent FROM fleet_accounting.ledger WHERE subscription_id = $1`,
			rc.SubscriptionID).Scan(&origSpent), "reread original spent")
		if origSpent != 100 {
			t.Fatal("the original spend changed")
		}
		c.wantRows(rc, scA, key, w, 100)
	})

	run("changed_input_conflicts", func(t *testing.T) {
		base := catalog.Request{DisplayName: "base", QuotaBytes: "7", ExpiresAt: &end}
		key := catKey(30)
		rc := c.ok(a, key, base, false)
		counts := c.counts()
		later := end.Add(-time.Nanosecond)
		for _, v := range []struct {
			step string
			req  catalog.Request
		}{
			{"name", catalog.Request{DisplayName: "base ", QuotaBytes: "7", ExpiresAt: &end}},
			{"quota", catalog.Request{DisplayName: "base", QuotaBytes: "8", ExpiresAt: &end}},
			{"unlimited", catalog.Request{DisplayName: "base", ExpiresAt: &end}},
			{"expiry", catalog.Request{DisplayName: "base", QuotaBytes: "7", ExpiresAt: &later}},
			{"no expiry", catalog.Request{DisplayName: "base", QuotaBytes: "7"}},
		} {
			c.refuses("conflict "+v.step, c.create(a, key, v.req), catalog.ErrIdempotencyConflict)
			c.same("conflict "+v.step, counts)
		}
		ukey := catKey(31)
		c.ok(a, ukey, catalog.Request{DisplayName: "u"}, false)
		counts = c.counts()
		c.refuses("unlimited versus zero", c.create(a, ukey, catalog.Request{DisplayName: "u", QuotaBytes: "0"}), catalog.ErrIdempotencyConflict)
		c.same("unlimited versus zero", counts)
		// The same instant in another zone is the same request.
		other := end.In(zone(-7))
		if again := c.ok(a, key, catalog.Request{DisplayName: "base", QuotaBytes: "7", ExpiresAt: &other}, true); again != rc {
			t.Fatal("the same instant must replay")
		}
		c.same("same instant", counts)
	})

	run("separate_targets_and_owners", func(t *testing.T) {
		key, req := catKey(40), catalog.Request{DisplayName: "scoped", QuotaBytes: "9"}
		w := catWant{name: "scoped", quota: "9"}
		aTB, aOB := &catAuth{scope: scTB}, &catAuth{scope: scOB}
		before := c.counts()
		r1, r2, r3 := c.ok(a, key, req, false), c.ok(aTB, key, req, false), c.ok(aOB, key, req, false)
		if r1.OperationID == r2.OperationID || r1.OperationID == r3.OperationID || r2.OperationID == r3.OperationID ||
			r1.SubscriptionID == r2.SubscriptionID || r1.SubscriptionID == r3.SubscriptionID || r2.SubscriptionID == r3.SubscriptionID {
			t.Fatal("scopes must not share results")
		}
		c.same("three scopes", c.plus(before, 3))
		c.wantRows(r1, scA, key, w, 0)
		c.wantRows(r2, scTB, key, w, 0)
		c.wantRows(r3, scOB, key, w, 0)
		if c.ok(aTB, key, req, true) != r2 || c.ok(aOB, key, req, true) != r3 {
			t.Fatal("a replay must stay in its scope")
		}
		for _, f := range []struct {
			step string
			auth *catAuth
			id   string
		}{{"other target", aTB, r1.SubscriptionID}, {"other owner", aOB, r1.SubscriptionID}, {"other scope", a, r2.SubscriptionID},
			{"missing", a, catMissing}} {
			s, err := c.get(f.auth, f.id)
			c.refusesGet(f.step, s, err, catalog.ErrNotFound)
		}
		s, err := c.get(aOB, r3.SubscriptionID)
		pgMust(t, err, "own lookup")
		c.wantSnap(s, r3, w, 1, true, true, false)
	})

	run("authorization_is_never_reused", func(t *testing.T) {
		key, req := catKey(50), catalog.Request{DisplayName: "guarded", QuotaBytes: "3"}
		c.secret(key, "guarded")
		rc := c.ok(a, key, req, false)
		counts := c.counts()
		deny := &catAuth{scope: scA, err: errors.New(catDenyText)}
		c.refuses("withdrawn replay", c.create(deny, key, req), catalog.ErrDenied)
		c.refuses("withdrawn fresh key", c.create(deny, catKey(51), req), catalog.ErrDenied)
		s, err := c.get(deny, rc.SubscriptionID)
		c.refusesGet("withdrawn lookup", s, err, catalog.ErrDenied)
		for _, bad := range []catalog.Scope{{}, {OwnerID: catOwnerA}, {TargetID: catTargetA}, {OwnerID: "not-a-uuid", TargetID: catTargetA},
			{OwnerID: catOwnerA, TargetID: catTargetA + "x"}} {
			m := &catAuth{scope: bad}
			c.refuses("malformed scope", c.create(m, key, req), catalog.ErrDenied)
			s, err := c.get(m, rc.SubscriptionID)
			c.refusesGet("malformed scope lookup", s, err, catalog.ErrDenied)
		}
		c.same("denied calls", counts)
		// Missing authorizer: denied, not unavailable.
		rec, replayed, err := catalog.New(l.db, nil).Create(ctx, key, req)
		c.refuses("no authorizer", catRes{rec, replayed, err}, catalog.ErrDenied)
		// Toggling the same callback: each call decides again.
		a.set(scA, errors.New(catDenyText))
		c.refuses("callback withdrawn", c.create(a, key, req), catalog.ErrDenied)
		a.set(scA, nil)
		if c.ok(a, key, req, true) != rc {
			t.Fatal("a restored authorization must replay the original")
		}
		c.same("withdrawal and restore", counts)
	})

	run("injected_failures_leave_nothing", func(t *testing.T) {
		req, w := catalog.Request{DisplayName: "fault", QuotaBytes: "11"}, catWant{name: "fault", quota: "11"}
		null := `CREATE FUNCTION public.fixture_cat_null() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`
		fail := `CREATE FUNCTION public.fixture_cat_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture deferred failure'; END $$`
		for i, f := range []catFault{
			{[]string{null, `CREATE TRIGGER fixture_cat_sub BEFORE INSERT ON fleet_core.subscription FOR EACH ROW EXECUTE FUNCTION public.fixture_cat_null()`},
				[]string{`DROP TRIGGER IF EXISTS fixture_cat_sub ON fleet_core.subscription`, `DROP FUNCTION IF EXISTS public.fixture_cat_null()`}},
			{[]string{null, `CREATE TRIGGER fixture_cat_out BEFORE INSERT ON fleet_core.outbox FOR EACH ROW EXECUTE FUNCTION public.fixture_cat_null()`},
				[]string{`DROP TRIGGER IF EXISTS fixture_cat_out ON fleet_core.outbox`, `DROP FUNCTION IF EXISTS public.fixture_cat_null()`}},
			{[]string{fail, `CREATE CONSTRAINT TRIGGER fixture_cat_late AFTER INSERT ON fleet_core.outbox DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.fixture_cat_fail()`},
				[]string{`DROP TRIGGER IF EXISTS fixture_cat_late ON fleet_core.outbox`, `DROP FUNCTION IF EXISTS public.fixture_cat_fail()`}},
		} {
			c.faulty(a, f, catKey(60+i), req, w)
		}
	})

	run("contention_on_a_fresh_key", func(t *testing.T) {
		same := catalog.Request{DisplayName: "race", QuotaBytes: "13"}
		call := func(key string, r catalog.Request) func(context.Context) catRes {
			return func(ctx context.Context) catRes {
				rc, replayed, err := catalog.New(l.db, a.fn).Create(ctx, key, r)
				return catRes{rc, replayed, err}
			}
		}
		before, calls := c.counts(), a.n()
		res := c.contend([2]func(context.Context) catRes{call(catKey(70), same), call(catKey(70), same)})
		if a.n() != calls+2 {
			t.Fatal("each racer must be authorized once")
		}
		if res[0].err != nil || res[1].err != nil || res[0].rc != res[1].rc || res[0].replayed == res[1].replayed {
			t.Fatal("identical racers must share one creation and one replay")
		}
		c.same("identical race", c.plus(before, 1))
		c.wantRows(res[0].rc, scA, catKey(70), catWant{name: "race", quota: "13"}, 0)

		diff := catalog.Request{DisplayName: "race-other", QuotaBytes: "13"}
		before = c.counts()
		res = c.contend([2]func(context.Context) catRes{call(catKey(71), same), call(catKey(71), diff)})
		win, lose := 0, 1
		if res[0].err != nil {
			win, lose = 1, 0
		}
		if res[win].err != nil || res[win].replayed {
			t.Fatal("conflicting racers must yield one creation")
		}
		c.refuses("losing racer", res[lose], catalog.ErrIdempotencyConflict)
		c.same("conflicting race", c.plus(before, 1))
		w := catWant{name: "race", quota: "13"}
		if win == 1 {
			w.name = "race-other"
		}
		c.wantRows(res[win].rc, scA, catKey(71), w, 0)
	})

	run("bound_creation_with_initial_bearer", func(t *testing.T) { catBoundOps(c, a, scA) })

	var left int
	pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'fixture_cat%'`).Scan(&left), "final fixture check")
	if left != 0 {
		t.Fatal("a fault fixture remains")
	}
}

type catBoundSnap struct {
	cc catCounts
	nb int
}

func (c *catLab) bsnap() catBoundSnap {
	c.t.Helper()
	s := catBoundSnap{cc: c.counts()}
	pgMust(c.t, c.l.db.QueryRowContext(c.ctx, `SELECT count(*) FROM fleet_feed.bearer_credential`).Scan(&s.nb), "bearer count")
	return s
}

func (c *catLab) bsame(step string, want catBoundSnap) {
	c.t.Helper()
	if c.bsnap() != want {
		c.t.Fatal("row counts differ: " + step)
	}
}

// createB requires exactly one authorization for the bound capability.
func (c *catLab) createB(a *catAuth, key string, r catalog.Request, ini bearer.Initial) catRes {
	c.t.Helper()
	before := a.n()
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	defer cancel()
	rc, replayed, err := catalog.New(c.l.db, a.fn).CreateWithBearer(ctx, key, r, ini)
	if a.n() != before+1 {
		c.t.Fatal("authorization must run exactly once per bound create")
	}
	if act, id := a.last(); act != catalog.CreateBoundSubscription || id != "" {
		c.t.Fatal("unexpected authorization arguments for bound create")
	}
	return catRes{rc, replayed, err}
}

func (c *catLab) okB(a *catAuth, key string, r catalog.Request, ini bearer.Initial, replayed bool) catalog.Receipt {
	c.t.Helper()
	res := c.createB(a, key, r, ini)
	if res.err != nil || res.replayed != replayed {
		c.t.Fatal("bound create did not succeed as expected")
	}
	ids := map[string]bool{}
	for _, id := range []string{res.rc.OperationID, res.rc.AccountID, res.rc.SubscriptionID} {
		if !catUUID.MatchString(id) || ids[id] {
			c.t.Fatal("receipt identifiers must be distinct canonical UUIDs")
		}
		ids[id] = true
	}
	c.secret(res.rc.OperationID, res.rc.AccountID, res.rc.SubscriptionID)
	return res.rc
}

// binding reads the stored row for one digest.
func (c *catLab) binding(d bearer.Digest) (acct, sub, rev string, revoked, found bool) {
	c.t.Helper()
	err := c.l.db.QueryRowContext(c.ctx, `SELECT account_id::text, subscription_id::text, bearer_revision, revoked
FROM fleet_feed.bearer_credential WHERE digest = $1`, d[:]).Scan(&acct, &sub, &rev, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, false
	}
	pgMust(c.t, err, "read binding")
	return acct, sub, rev, revoked, true
}

func (c *catLab) wantBinding(step string, d bearer.Digest, rc catalog.Receipt, rev string, revoked bool) {
	c.t.Helper()
	a, s, r, v, ok := c.binding(d)
	if !ok || a != rc.AccountID || s != rc.SubscriptionID || r != rev || v != revoked {
		c.t.Fatal("the stored binding differs: " + step)
	}
}

func (c *catLab) history(id string) int {
	c.t.Helper()
	var n int
	pgMust(c.t, c.l.db.QueryRowContext(c.ctx, `SELECT count(*) FROM fleet_feed.bearer_credential
WHERE account_id = $1 OR subscription_id = $1`, id).Scan(&n), "binding history")
	return n
}

func (c *catLab) ledgerRow(sub string) [5]sql.NullInt64 {
	c.t.Helper()
	var l [5]sql.NullInt64
	pgMust(c.t, c.l.db.QueryRowContext(c.ctx, `SELECT epoch, quota, spent, reserved, quarantined
FROM fleet_accounting.ledger WHERE subscription_id = $1`, sub).Scan(&l[0], &l[1], &l[2], &l[3], &l[4]), "read ledger")
	return l
}

// catBoundOps covers CreateWithBearer against the real database. Keys, segments
// and digests are isolated per step; no table is assumed empty.
func catBoundOps(c *catLab, a *catAuth, sc catalog.Scope) {
	t, l, ctx := c.t, c.l, c.ctx
	key32 := make([]byte, 32)
	for i := range key32 {
		key32[i] = byte(0x41 + i)
	}
	c.secret(hex.EncodeToString(key32), "synthetic-bound")
	auth, err := bearer.New(key32, "synthetic-bound-probe-0001", bearer.Postgres(l.db))
	pgMust(t, err, "bearer new")
	prep := func(seg string) (bearer.Initial, bearer.Digest) {
		t.Helper()
		ini, err := auth.PrepareInitial(seg)
		pgMust(t, err, "prepare initial")
		want, err := bearer.Derive(key32, seg)
		pgMust(t, err, "derive digest")
		got, ok := ini.Digest()
		if !ok || got != want {
			t.Fatal("the prepared initial differs from the independent digest")
		}
		c.secret(seg, hex.EncodeToString(want[:]), string(want[:]))
		return ini, want
	}
	look := func(step string, d bearer.Digest, rc catalog.Receipt, rev string, cur bool) {
		t.Helper()
		rec, found, err := bearer.Postgres(l.db)(ctx, d)
		if err != nil || !found || rec.Digest != d || rec.AccountID != rc.AccountID || rec.SubscriptionID != rc.SubscriptionID ||
			rec.BearerRevision != rev || rec.Current != cur {
			t.Fatal("the directory lookup differs: " + step)
		}
	}
	req := catalog.Request{DisplayName: "bound", QuotaBytes: "50"}
	w := catWant{name: "bound", quota: "50"}

	// Fresh creation, replay, conflicts and denial.
	ini, dig := prep("synthetic-bound-seg-0001")
	ini2, dig2 := prep("synthetic-bound-seg-0002")
	key := catKey(200)
	c.secret(key)
	if _, _, _, _, found := c.binding(dig); found {
		t.Fatal("the digest must be absent before creation")
	}
	before := c.bsnap()
	rc := c.okB(a, key, req, ini, false)
	after := c.bsnap()
	if after.cc != c.plus(before.cc, 1) || after.nb != before.nb+1 {
		t.Fatal("a bound create must add one creation and one binding")
	}
	c.wantRows(rc, sc, key, w, 0)
	c.wantBinding("fresh", dig, rc, "1", false)
	if c.history(rc.AccountID) != 1 || c.history(rc.SubscriptionID) != 1 {
		t.Fatal("unexpected binding history")
	}
	look("fresh", dig, rc, "1", true)
	ledger := c.ledgerRow(rc.SubscriptionID)

	if again := c.okB(a, key, req, ini, true); again != rc {
		t.Fatal("a bound replay changed the receipt")
	}
	c.bsame("replay", after)
	if c.ledgerRow(rc.SubscriptionID) != ledger {
		t.Fatal("a replay changed the ledger")
	}

	c.refuses("changed digest", c.createB(a, key, req, ini2), catalog.ErrIdempotencyConflict)
	c.refuses("bound then plain", c.create(a, key, req), catalog.ErrIdempotencyConflict)
	pkey := catKey(201)
	c.ok(a, pkey, req, false)
	pafter := c.bsnap()
	c.refuses("plain then bound", c.createB(a, pkey, req, ini2), catalog.ErrIdempotencyConflict)
	c.bsame("conflicts", pafter)
	if _, _, _, _, found := c.binding(dig2); found {
		t.Fatal("a conflicting create stored a binding")
	}

	deny := &catAuth{scope: sc, err: errors.New(catDenyText)}
	c.refuses("denied bound replay", c.createB(deny, key, req, ini), catalog.ErrDenied)
	c.refuses("denied bound fresh", c.createB(deny, catKey(202), req, ini2), catalog.ErrDenied)
	c.bsame("denials", pafter)

	// A digest already in history is never adopted, live or revoked.
	c.refuses("digest collision", c.createB(a, catKey(203), req, ini), catalog.ErrUnavailable)
	c.bsame("collision", pafter)
	c.exec("revoke original", `UPDATE fleet_feed.bearer_credential SET revoked = true WHERE digest = $1 AND NOT revoked`, dig[:])
	c.refuses("revoked digest collision", c.createB(a, catKey(204), req, ini), catalog.ErrUnavailable)
	c.bsame("revoked collision", pafter)

	// Replay after revocation and a newer generation: receipt only, no revival.
	_, dig3 := prep("synthetic-bound-seg-0003")
	c.exec("newer generation", `INSERT INTO fleet_feed.bearer_credential (digest, account_id, subscription_id, bearer_revision, revoked)
VALUES ($1, $2, $3, '2', false)`, dig3[:], rc.AccountID, rc.SubscriptionID)
	mid := c.bsnap()
	if again := c.okB(a, key, req, ini, true); again != rc {
		t.Fatal("a replay after rotation changed the receipt")
	}
	c.bsame("replay after rotation", mid)
	c.wantBinding("original stays revoked", dig, rc, "1", true)
	c.wantBinding("newer generation", dig3, rc, "2", false)
	look("original not current", dig, rc, "1", false)
	look("newer current", dig3, rc, "2", true)
	if c.ledgerRow(rc.SubscriptionID) != ledger {
		t.Fatal("the ledger changed")
	}
	c.wantRows(rc, sc, key, w, 0)

	// Injected failures leave nothing; the same key then creates afresh.
	mk := func(name, body string) catFault {
		fn := "fixture_cat_" + name
		return catFault{
			up: []string{`CREATE FUNCTION public.` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + body + ` END $$`,
				`CREATE TRIGGER ` + fn + ` BEFORE INSERT ON fleet_feed.bearer_credential FOR EACH ROW EXECUTE FUNCTION public.` + fn + `()`},
			down: []string{`DROP TRIGGER IF EXISTS ` + fn + ` ON fleet_feed.bearer_credential`, `DROP FUNCTION IF EXISTS public.` + fn + `()`},
		}
	}
	for i, f := range []catFault{
		mk("bnull", `RETURN NULL;`),
		mk("bdig", `NEW.digest := decode(repeat('ab', 32), 'hex'); RETURN NEW;`),
		mk("brev", `NEW.revoked := true; RETURN NEW;`),
	} {
		fi, fd := prep("synthetic-bound-fault-000" + strconv.Itoa(i))
		fkey := catKey(210 + i)
		base := c.bsnap()
		down := func() {
			for _, q := range f.down {
				_, _ = l.db.ExecContext(ctx, q)
			}
		}
		t.Cleanup(down)
		for _, q := range f.up {
			c.exec("create fault fixture", q)
		}
		c.refuses("injected failure", c.createB(a, fkey, req, fi), catalog.ErrUnavailable)
		c.bsame("injected failure", base)
		down()
		frc := c.okB(a, fkey, req, fi, false)
		if s := c.bsnap(); s.cc != c.plus(base.cc, 1) || s.nb != base.nb+1 {
			t.Fatal("the retry must add exactly one creation and binding")
		}
		c.wantRows(frc, sc, fkey, w, 0)
		c.wantBinding("retry", fd, frc, "1", false)
	}

	// Two creations with the same digest under different keys: one wins.
	ci, cd := prep("synthetic-bound-race-0001")
	call := func(k string) func(context.Context) catRes {
		return func(ctx context.Context) catRes {
			rc, replayed, err := catalog.New(l.db, a.fn).CreateWithBearer(ctx, k, req, ci)
			return catRes{rc, replayed, err}
		}
	}
	base := c.bsnap()
	res := c.contend([2]func(context.Context) catRes{call(catKey(220)), call(catKey(221))})
	win, lose := 0, 1
	if res[0].err != nil {
		win, lose = 1, 0
	}
	if res[win].err != nil || res[win].replayed {
		t.Fatal("exactly one racer must create")
	}
	c.refuses("losing racer", res[lose], catalog.ErrUnavailable)
	if s := c.bsnap(); s.cc != c.plus(base.cc, 1) || s.nb != base.nb+1 {
		t.Fatal("the race must leave one creation and one binding")
	}
	wk := catKey(220 + win)
	c.wantRows(res[win].rc, sc, wk, w, 0)
	c.wantBinding("race", cd, res[win].rc, "1", false)

	// After-event recheck: an AFTER INSERT trigger on the outbox revokes only
	// the generation 1 row of the operation's subscription, without raising.
	ri, rd := prep("synthetic-bound-after-0001")
	rkey := catKey(230)
	c.secret(rkey)
	const afterFn = "fixture_cat_bafter"
	afterDown := func() {
		_, _ = l.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+afterFn+` ON fleet_core.outbox`)
		_, _ = l.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS public.`+afterFn+`()`)
	}
	t.Cleanup(afterDown)
	c.exec("create after fixture function", `CREATE FUNCTION public.`+afterFn+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
UPDATE fleet_feed.bearer_credential SET revoked = true
WHERE bearer_revision = '1' AND subscription_id = (SELECT o.result_subscription_id FROM fleet_core.operation o WHERE o.id = NEW.operation_id);
RETURN NULL; END $$`)
	c.exec("create after fixture trigger", `CREATE TRIGGER `+afterFn+` AFTER INSERT ON fleet_core.outbox FOR EACH ROW EXECUTE FUNCTION public.`+afterFn+`()`)
	abase := c.bsnap()
	c.refuses("after-event revocation", c.createB(a, rkey, req, ri), catalog.ErrUnavailable)
	c.bsame("after-event revocation", abase)
	if _, _, _, _, found := c.binding(rd); found {
		t.Fatal("a rolled back create left a binding")
	}
	afterDown()
	arc := c.okB(a, rkey, req, ri, false)
	if s := c.bsnap(); s.cc != c.plus(abase.cc, 1) || s.nb != abase.nb+1 {
		t.Fatal("the clean retry must add exactly one creation and binding")
	}
	c.wantRows(arc, sc, rkey, w, 0)
	c.wantBinding("after-event retry", rd, arc, "1", false)

	// A conflicting historical row on a fresh identity: same subscription,
	// different account, revoked. Replay is unavailable and mutates nothing.
	hi, hd := prep("synthetic-bound-hist-0001")
	hkey := catKey(231)
	hrc := c.okB(a, hkey, req, hi, false)
	other := c.ok(a, catKey(232), req, false)
	_, dh := prep("synthetic-bound-hist-0002")
	c.exec("conflicting history", `INSERT INTO fleet_feed.bearer_credential (digest, account_id, subscription_id, bearer_revision, revoked)
VALUES ($1, $2, $3, '2', true)`, dh[:], other.AccountID, hrc.SubscriptionID)
	hbase := c.bsnap()
	c.refuses("conflicting history replay", c.createB(a, hkey, req, hi), catalog.ErrUnavailable)
	c.bsame("conflicting history replay", hbase)
	c.wantBinding("history original untouched", hd, hrc, "1", false)
	if a2, s2, r2, v2, ok := c.binding(dh); !ok || a2 != other.AccountID || s2 != hrc.SubscriptionID || r2 != "2" || !v2 {
		t.Fatal("the conflicting history row changed")
	}
}
