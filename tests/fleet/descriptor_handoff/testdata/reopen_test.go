//go:build fleet_descriptor_handoff && fleet_publication_pg

// Second-process read of the publication stored by TestPublicationPostgresJourney.
// Run only through postgres.sh, after that test has exited. Read-only: SELECT
// only, no writer, no bootstrap, no usage proof. Every value here is synthetic;
// failures print fixed step names only.
package descriptorhandoff_test

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
	_ "github.com/lib/pq"
)

// Constants of the original writer subtest (fresh revision, seq 849).
const (
	reopenRevision = "9007199254741843"
	reopenObject   = "fixture-pg-object-850"
	reopenSeq      = 850
)

func TestStoredFeedReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	// The same safety checks as newPGLab, before any read.
	if os.Getenv("FLEET_PUBLICATION_TEST_PG") != "yes" {
		t.Fatal("isolated PG fixture required")
	}
	for _, name := range pgPubAmbient {
		if _, set := os.LookupEnv(name); set {
			t.Fatal("ambient PostgreSQL configuration is not allowed")
		}
	}
	if !filepath.IsAbs(os.Getenv("HANDOFF_CONTRACTS_V1")) {
		t.Fatal("an absolute contract fixture root is required")
	}
	if !pgBounded(ctx) {
		t.Fatal("test context must be bounded")
	}
	db, err := sql.Open("postgres", pgPubDSN)
	pgMust(t, err, "open")
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(2)
	var ok bool
	pgMust(t, db.QueryRowContext(ctx, `SELECT current_setting('server_version_num') = '170005'
 AND inet_server_addr() IS NULL AND current_setting('listen_addresses') = ''
 AND current_database() = 'fleet_publication_test' AND current_user = 'postgres' AND session_user = 'postgres'
 AND current_setting('transaction_read_only') = 'off'`).Scan(&ok), "fixture identity")
	if !ok {
		t.Fatal("unexpected DB fixture")
	}

	// Independent reconstruction of the synthetic authority and object frags.
	m := newManagedJourney(t)
	m.publish(reopenRevision, reopenObject, [2]string{}, nil)
	pk := handoff.PublicationKey{Scope: m.x.owner.scope, Revision: reopenRevision, ObjectID: reopenObject}
	l := &pgLab{ctx: ctx, db: db, pins: map[handoff.PublicationKey]string{pk: pinnedRef(reopenSeq)}}
	l.secrets = append(l.secrets, reopenObject, pinnedRef(reopenSeq))

	rc := *m.x.j.authority.Receipt
	if rc.Revision != reopenRevision || rc.Header.Usage.UpBytes != "0" || rc.Header.Usage.DownBytes != "17" || rc.Header.Usage.Reason != "" {
		t.Fatal("unexpected reconstructed receipt")
	}
	const epoch = 11
	at := time.Date(2026, time.December, 24, 11, 0, 0, 0, time.UTC)
	stream := func(n int) pgusage.Reporter {
		return pgusage.Reporter{Chain: usageID(1, n), Incarnation: usageID(4, n), Node: usageID(2, n), Assignment: usageID(3, n), Generation: 1, MinAck: 1}
	}
	roster := func(floor602 uint64) []pgusage.Reporter {
		rs := []pgusage.Reporter{stream(601), stream(602), stream(603)}
		rs[1].MinAck = floor602
		return rs
	}
	cover := func(rs []pgusage.Reporter) pgusage.Coverage {
		return pgusage.Coverage{Subscription: pgPubSubscription, Epoch: epoch, VerifiedAt: rc.AsOf, ValidUntil: rc.ValidUntil.Add(time.Hour), Reporters: rs}
	}
	clock := m.x.j.authority.Context.Now
	now := func() time.Time { return clock }

	// The current ledger is independently read as 0 up / 22 down.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	pgMust(t, err, "begin covered transaction")
	u, err := pgusage.ReadCovered(ctx, tx, cover(roster(1)), clock)
	pgMust(t, tx.Rollback(), "rollback")
	if err != nil || u.UpBytes != "0" || u.DownBytes != "22" || u.Reason != "" || !u.ObservedAt.Equal(at) {
		t.Fatal("unexpected current coverage usage")
	}

	// The stored 0/17 receipt is served from the stored pair alone, from a new process.
	floor := uint64(1)
	source := func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		v, err := l.owner(m)(ctx, tx, key)
		if err != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, err
		}
		return v, cover(roster(floor)), nil
	}
	objects := 0
	protected := l.object(m)
	counted := func(ctx context.Context, tx *sql.Tx, k handoff.PublicationKey, s string) (pgread.Protected, error) {
		objects++
		return protected(ctx, tx, k, s)
	}
	var hs [2]http.Handler
	for i, b64 := range []bool{false, true} {
		load := pgread.New(db, pgread.StoredOwner(source, now), counted)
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
	for i, b64 := range []bool{false, true} {
		objects = 0
		l.wantServed(t, m, hs[i], b64, clientA, clientB)
		if objects != 1 {
			t.Fatal("expected exactly one object read")
		}
	}

	// A floor above the acknowledged one is refused before any object entry.
	floor = 2
	objects = 0
	l.wantFailure(t, m, hs, false, "UNTRUSTED_SNAPSHOT")
	if objects != 0 {
		t.Fatal("an object callback ran before refusal")
	}
}
