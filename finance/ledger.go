package finance

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrForbidden      = errors.New("finance access denied")
	ErrNotFound       = errors.New("finance period not found")
	ErrMonth          = errors.New("finance period must be YYYY-MM")
	ErrCurrency       = errors.New("invalid or mismatched finance currency")
	ErrLocation       = errors.New("finance operator timezone is required")
	ErrRevision       = errors.New("finance period revision conflict")
	ErrMutationKey    = errors.New("finance mutation key is required")
	ErrReplayConflict = errors.New("finance mutation key already used for a different request")
	ErrUnavailable    = errors.New("finance ledger unavailable")
)

const monthLayout = "2006-01"

type Month string

func (m Month) date() (time.Time, error) {
	t, err := time.Parse(monthLayout, string(m))
	if err != nil || t.Year() == 0 || t.Format(monthLayout) != string(m) {
		return time.Time{}, ErrMonth
	}
	return t, nil
}

// Actor is a trusted claim from the caller's authorization boundary. Never
// populate it from a request body or a claimed role in unverified input.
type Actor struct {
	Role Role
	ID   string
}

type Role uint8

const (
	Admin Role = iota + 1
	Subscriber
)

func (a Actor) has(role Role) bool { return a.Role == role && strings.TrimSpace(a.ID) != "" }

// Draft is a full replacement of the manually entered fields for one month.
// OpeningBalance can be signed; Income and Expense cannot.
type Draft struct {
	Currency       string
	Income         Minor
	Expense        Minor
	OpeningBalance Minor
	AdminNote      string
}

// AdminPeriod is visible only to authorized admins of this service ledger.
type AdminPeriod struct {
	Month            Month
	Draft            Draft
	EffectiveOpening Minor
	Net              Minor
	Balance          Minor
	Revision         uint64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Mutation is local metadata. A create expects revision zero. Keys are opaque
// and unique within this ledger across actors, periods, and mutation kinds.
type Mutation struct {
	Key              string
	ExpectedRevision uint64
}

type Receipt struct {
	Revision       uint64
	LedgerRevision uint64
}

type Action uint8

const (
	DraftSaved Action = iota + 1
	CarryRecomputed
	SnapshotPublished
	SnapshotWithdrawn
)

type AuditEntry struct {
	Month            Month
	Action           Action
	ActorID          string
	At               time.Time
	PreviousRevision uint64
	Revision         uint64
	LedgerRevision   uint64
}

type request struct {
	actorID string
	month   Month
	expect  uint64
	action  Action
	draft   Draft
}

type replay struct {
	request request
	receipt Receipt
}

// Ledger is an in-memory ledger for a single service and reporting currency.
// It must not be copied. Construct it with NewLedger.
type Ledger struct {
	mu           sync.RWMutex
	currency     string
	location     *time.Location
	now          func() time.Time
	periods      map[Month]AdminPeriod
	publications map[Month]publication
	audit        []AuditEntry
	replays      map[string]replay
	revision     uint64
}

// NewLedger takes the service's configured ISO 4217 currency code and timezone.
// The domain checks canonical code syntax and rejects mismatched currency; the
// configuration boundary supplies registry membership and minor-unit exponent.
// A nil clock means time.Now. A custom clock must be safe to call concurrently.
func NewLedger(currency string, location *time.Location, now func() time.Time) (*Ledger, error) {
	if len(currency) != 3 {
		return nil, ErrCurrency
	}
	for _, c := range currency {
		if c < 'A' || c > 'Z' {
			return nil, ErrCurrency
		}
	}
	if location == nil {
		return nil, ErrLocation
	}
	if now == nil {
		now = time.Now
	}
	return &Ledger{
		currency: currency, location: location, now: now,
		periods: make(map[Month]AdminPeriod), replays: make(map[string]replay),
		publications: make(map[Month]publication),
	}, nil
}

func (l *Ledger) authorize(actor Actor, role Role) error {
	if !actor.has(role) {
		return ErrForbidden
	}
	if l == nil || l.now == nil {
		return ErrUnavailable
	}
	return nil
}

func (l *Ledger) GetDraft(actor Actor, month Month) (AdminPeriod, error) {
	if err := l.authorize(actor, Admin); err != nil {
		return AdminPeriod{}, err
	}
	if _, err := month.date(); err != nil {
		return AdminPeriod{}, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	p, ok := l.periods[month]
	if !ok {
		return AdminPeriod{}, ErrNotFound
	}
	return p, nil
}

func (l *Ledger) ListDrafts(actor Actor) ([]AdminPeriod, error) {
	if err := l.authorize(actor, Admin); err != nil {
		return nil, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	months := make([]Month, 0, len(l.periods))
	for month := range l.periods {
		months = append(months, month)
	}
	slices.Sort(months)
	periods := make([]AdminPeriod, 0, len(months))
	for _, month := range months {
		periods = append(periods, l.periods[month])
	}
	return periods, nil
}

func (l *Ledger) Audit(actor Actor) ([]AuditEntry, error) {
	if err := l.authorize(actor, Admin); err != nil {
		return nil, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.audit), nil
}

func (l *Ledger) SaveDraft(actor Actor, month Month, m Mutation, draft Draft) (Receipt, error) {
	return l.mutate(actor, month, m, DraftSaved, draft, func(p AdminPeriod, at time.Time, revision uint64) error {
		if draft.Currency != l.currency {
			return ErrCurrency
		}
		if err := validateTotals(draft.Income, draft.Expense); err != nil {
			return err
		}
		p.Draft = draft
		changed, err := l.planCarry(p)
		if err != nil {
			return err
		}
		l.record(changed[0], DraftSaved, actor.ID, at, revision)
		for _, next := range changed[1:] {
			l.record(next, CarryRecomputed, actor.ID, at, revision)
		}
		return nil
	})
}

// mutate serializes the authorization-checked write. The operation must finish
// all validation before making state changes. Only successes reserve a key.
func (l *Ledger) mutate(actor Actor, month Month, m Mutation, action Action, draft Draft, apply func(AdminPeriod, time.Time, uint64) error) (Receipt, error) {
	if err := l.authorize(actor, Admin); err != nil {
		return Receipt{}, err
	}
	if _, err := month.date(); err != nil {
		return Receipt{}, err
	}
	if strings.TrimSpace(m.Key) == "" {
		return Receipt{}, ErrMutationKey
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	req := request{actorID: actor.ID, month: month, expect: m.ExpectedRevision, action: action, draft: draft}
	if previous, ok := l.replays[m.Key]; ok {
		if previous.request != req {
			return Receipt{}, ErrReplayConflict
		}
		return previous.receipt, nil
	}
	p, ok := l.periods[month]
	if !ok {
		if action != DraftSaved {
			return Receipt{}, ErrNotFound
		}
		p.Month = month
	}
	if p.Revision != m.ExpectedRevision {
		return Receipt{}, ErrRevision
	}
	next := l.revision + 1
	if err := apply(p, l.now().UTC(), next); err != nil {
		return Receipt{}, err
	}
	l.revision = next
	r := Receipt{Revision: p.Revision + 1, LedgerRevision: next}
	l.replays[m.Key] = replay{request: req, receipt: r}
	return r, nil
}

func (l *Ledger) record(p AdminPeriod, action Action, actorID string, at time.Time, ledgerRev uint64) {
	if p.Revision == 0 {
		p.CreatedAt = at
	}
	p.UpdatedAt = at
	p.Revision++
	l.periods[p.Month] = p
	l.audit = append(l.audit, AuditEntry{
		Month: p.Month, Action: action, ActorID: actorID, At: at,
		PreviousRevision: p.Revision - 1, Revision: p.Revision, LedgerRevision: ledgerRev,
	})
}
