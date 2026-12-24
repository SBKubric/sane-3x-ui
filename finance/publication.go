package finance

import (
	"errors"
	"time"
)

var ErrNotPublished = errors.New("finance period has no active publication")

// Projection is the preview of public measurements without admin metadata.
// The FC adapter must map its getters explicitly into the approved wire DTO.
type Projection struct {
	month    Month
	currency string
	coverage Coverage
}

func (p Projection) Month() Month       { return p.month }
func (p Projection) Currency() string   { return p.currency }
func (p Projection) Coverage() Coverage { return p.coverage }

// Snapshot is an immutable published value, not a reference to a ledger row.
// Its revision counts publications for this month, not private draft changes.
// A snapshot is returned only after explicit publication. It deliberately
// provides no wire representation. The zero value means no snapshot.
type Snapshot struct {
	projection  Projection
	publishedAt time.Time
	revision    uint64
}

func (s Snapshot) Projection() Projection { return s.projection }
func (s Snapshot) PublishedAt() time.Time { return s.publishedAt }
func (s Snapshot) Revision() uint64       { return s.revision }

type publication struct {
	snapshot Snapshot
	active   bool
}

func projectionFor(p AdminPeriod) (Projection, error) {
	coverage, err := MeasureCoverage(p.Draft.Income, p.Draft.Expense)
	if err != nil {
		return Projection{}, err
	}
	return Projection{month: p.Month, currency: p.Draft.Currency, coverage: coverage}, nil
}

func (l *Ledger) Preview(actor Actor, month Month, expectedRevision uint64) (Projection, error) {
	p, err := l.GetDraft(actor, month)
	if err != nil {
		return Projection{}, err
	}
	if p.Revision != expectedRevision {
		return Projection{}, ErrRevision
	}
	return projectionFor(p)
}

func (l *Ledger) Publish(actor Actor, month Month, m Mutation) (Receipt, error) {
	return l.mutate(actor, month, m, SnapshotPublished, Draft{}, func(p AdminPeriod, at time.Time, revision uint64) error {
		projection, err := projectionFor(p)
		if err != nil {
			return err
		}
		l.publications[month] = publication{active: true, snapshot: Snapshot{
			projection: projection, publishedAt: at,
			revision: l.publications[month].snapshot.revision + 1,
		}}
		l.record(p, SnapshotPublished, actor.ID, at, revision)
		return nil
	})
}

func (l *Ledger) Withdraw(actor Actor, month Month, m Mutation) (Receipt, error) {
	return l.mutate(actor, month, m, SnapshotWithdrawn, Draft{}, func(p AdminPeriod, at time.Time, revision uint64) error {
		previous := l.publications[month]
		if !previous.active {
			return ErrNotPublished
		}
		// Keep the revision as a tombstone so republication cannot reuse it.
		l.publications[month] = publication{snapshot: Snapshot{revision: previous.snapshot.revision}}
		l.record(p, SnapshotWithdrawn, actor.ID, at, revision)
		return nil
	})
}

// ReadCurrent only reads the subscriber-safe snapshot for the current month in
// the configured timezone. Missing data has no fallback to another month.
func (l *Ledger) ReadCurrent(actor Actor) (Snapshot, bool, error) {
	if err := l.authorize(actor, Subscriber); err != nil {
		return Snapshot{}, false, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	month := Month(l.now().In(l.location).Format(monthLayout))
	p := l.publications[month]
	if !p.active {
		return Snapshot{}, false, nil
	}
	return p.snapshot, true, nil
}
