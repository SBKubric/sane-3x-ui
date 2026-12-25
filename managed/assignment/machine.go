// Package assignment models one managed node's local apply/fence seam. It is not
// an HTTP agent, a move planner, or a runtime adapter for actual configurations.
package assignment

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	ErrInvalid     = errors.New("invalid assignment input")
	ErrScope       = errors.New("assignment scope does not match")
	ErrStale       = errors.New("stale assignment input")
	ErrBlocked     = errors.New("assignment cannot apply before fencing")
	ErrUnconfirmed = errors.New("runtime evidence is not confirmed")
	ErrClosed      = errors.New("assignment machine is closed")
	ErrUncertain   = errors.New("assignment state durability is uncertain; reopen required")
)

// Scope identifies one authorized assignment binding. Generation is a canonical
// decimal counter in the node's fence scope, not a document or topology revision.
type Scope struct {
	NodeID, ChainID, AssignmentID, Incarnation, Generation string
}

// Document is the local, already authorized CT topology input plus the issued
// operation binding. Artifact is a synthetic label, never a path or config body.
type Document struct {
	Scope            Scope
	OperationID      string
	TopologyRevision string
	DocumentRevision string
	Artifact         string
}

// Cursor identifies an exact cached representation, not an applied revision.
type Cursor struct {
	Scope                    Scope
	Protocol, Representation string
	DocumentRevision         string
}

func (d Document) Cursor() Cursor {
	return Cursor{Scope: d.Scope, Protocol: "1", Representation: "topology", DocumentRevision: d.DocumentRevision}
}

// Confirmation is the synchronous runtime's observation of its effective input.
type Confirmation struct {
	Document Document
	Digest   string
}

// Proof is local APPLIED evidence, not independent path verification or public activation.
type Proof struct {
	Confirmation
	VerifiedAt time.Time
}

// FenceEvidence must report a single current observation of all three facts. In
// particular, Stopped must still hold with revocation and restart blocking in place.
type FenceEvidence struct {
	Scope                            Scope
	Stopped, Revoked, RestartBlocked bool
}

// Runtime is a synchronous, trusted seam used here only with a fake. Apply
// replaces an exact scope idempotently; it must not schedule delayed starts or
// claim success before its effects take hold. Fence is idempotent and observes
// the exact old scope; confirmed revocation and restart blocking are irreversible
// and must survive runtime restarts. An error is not proof of no runtime effects.
// Calls are serialized and adapters must not call back into Machine.
type Runtime interface {
	Apply(Document) (Confirmation, error)
	Fence(Scope) (FenceEvidence, error)
}

// Status separates the durable received/persisted document from the last durable
// applied revisions. Those revisions are history, not a current ACK after reopen.
type Status struct {
	ReceivedDocumentRevision, AppliedDocumentRevision, AppliedTopologyRevision string
	Owner, Retiring                                                            bool
}

// Attempt is a one-shot, in-process apply ticket. Its identity is not serialized
// and cannot survive replacement, consumption, or reopening the machine.
type Attempt struct{ ticket *applyTicket }

type applyTicket struct{ document Document }

// Machine owns one journal and at most one possible runtime owner and one
// disabled staged target for that node. Do not copy a Machine.
type Machine struct {
	mu      sync.Mutex
	store   *journal
	runtime Runtime
	state   diskState
	pending Attempt
	live    bool // durable applied evidence confirmed in this open session
}

// Create initializes the private journal for a genuinely fresh node. It may
// not be used to replace missing state for a previously initialized runtime.
func Create(dir, nodeID string, r Runtime) (*Machine, error) {
	return openMachine(dir, nodeID, r, true)
}

// Open recovers a node's existing journal without starting or fencing runtime.
func Open(dir, nodeID string, r Runtime) (*Machine, error) {
	return openMachine(dir, nodeID, r, false)
}

func openMachine(dir, nodeID string, r Runtime, create bool) (*Machine, error) {
	if !uuid.MatchString(nodeID) || r == nil {
		return nil, ErrInvalid
	}
	j, s, err := openJournal(dir, nodeID, create)
	if err != nil {
		return nil, err
	}
	return &Machine{store: j, runtime: r, state: s}, nil
}

// Close releases the journal lock; it is not evidence that the runtime stopped.
func (m *Machine) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil {
		return nil
	}
	err := m.store.close()
	m.store, m.pending, m.live = nil, Attempt{}, false
	return err
}

func (m *Machine) usable() error {
	if m.store == nil {
		return ErrClosed
	}
	if m.store.uncertain {
		return ErrUncertain
	}
	return nil
}

func (m *Machine) commit(next diskState) error {
	if err := m.store.save(next); err != nil {
		return err
	}
	m.state = next
	return nil
}

// Stage records a previously authorized binding without starting or modifying
// the runtime. An exact repeat is idempotent; another target cannot displace it.
func (m *Machine) Stage(s Scope) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.usable(); err != nil {
		return err
	}
	if !s.valid() {
		return ErrInvalid
	}
	if s.NodeID != m.state.NodeID {
		return ErrScope
	}
	if m.state.Staged.Scope == s {
		return nil
	}
	if compare(s.Generation, m.state.HighGeneration) <= 0 {
		return ErrStale
	}
	if m.state.Staged != (slot{}) {
		return ErrBlocked
	}
	next := m.state
	next.Staged = slot{Scope: s}
	next.HighGeneration = s.Generation
	return m.commit(next)
}

// Receive records only a delivered document, atomically with its persisted
// cursor. The caller supplies the trusted binding independently of the payload.
// No receipt is published on write failure; neither a lost body nor 304 calls Receive.
func (m *Machine) Receive(expected Scope, d Document) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.usable(); err != nil {
		return err
	}
	if expected != d.Scope {
		return ErrScope
	}
	if !d.valid() {
		return ErrInvalid
	}
	next := m.state
	s, _ := next.lookup(expected)
	if s == nil {
		return ErrScope
	}
	if s.Retiring {
		return ErrBlocked
	}
	old := s.Document
	if old == d {
		return nil
	}
	if compare(d.DocumentRevision, old.DocumentRevision) <= 0 || compare(d.TopologyRevision, old.TopologyRevision) < 0 {
		return ErrStale
	}
	s.Document = d
	return m.commit(next)
}

func (m *Machine) Cursor(scope Scope) (Cursor, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usable() == nil {
		if s, _ := m.state.lookup(scope); s != nil && !s.Retiring && s.Document != (Document{}) {
			return s.Document.Cursor(), true
		}
	}
	return Cursor{}, false
}

func (m *Machine) Status(scope Scope) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.usable(); err != nil {
		return Status{}, err
	}
	s, owner := m.state.lookup(scope)
	if s == nil {
		return Status{}, ErrScope
	}
	return Status{
		ReceivedDocumentRevision: s.Document.DocumentRevision,
		AppliedDocumentRevision:  s.Applied.Document.DocumentRevision,
		AppliedTopologyRevision:  s.Applied.Document.TopologyRevision,
		Owner:                    owner, Retiring: s.Retiring,
	}, nil
}

// Prepare explicitly schedules local apply or retry for an exact persisted
// cursor, independently of whether transport returned matching 200 or 304.
// Use the current trusted binding as expected, not the scope from the cursor.
func (m *Machine) Prepare(expected Scope, c Cursor) (Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.usable(); err != nil {
		return Attempt{}, err
	}
	if expected != c.Scope {
		return Attempt{}, ErrScope
	}
	s, owner := m.state.lookup(expected)
	if s == nil {
		return Attempt{}, ErrScope
	}
	if s.Document == (Document{}) || s.Document.Cursor() != c {
		return Attempt{}, ErrStale
	}
	if s.Retiring || (!owner && m.state.Owner != (slot{})) {
		return Attempt{}, ErrBlocked
	}
	m.pending = Attempt{ticket: &applyTicket{document: s.Document}}
	return m.pending, nil
}

// Apply consumes the ticket once. The durable owner is written before the
// runtime may start, and local proof is returned only after a second durable
// write. A failed runtime or proof write therefore cannot allow another owner.
func (m *Machine) Apply(a Attempt) (Proof, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.usable(); err != nil {
		return Proof{}, err
	}
	if a == (Attempt{}) || a != m.pending {
		return Proof{}, ErrStale
	}
	m.pending = Attempt{}
	d := a.ticket.document
	s, owner := m.state.lookup(d.Scope)
	if s == nil || s.Document != d {
		return Proof{}, ErrStale
	}
	if s.Retiring || (!owner && m.state.Owner != (slot{})) {
		return Proof{}, ErrBlocked
	}
	if owner && m.live && s.Applied.Document == d {
		return s.Applied, nil
	}
	if !owner {
		next := m.state
		next.Owner, next.Staged = next.Staged, slot{}
		if err := m.commit(next); err != nil {
			return Proof{}, err
		}
	}
	m.live = false
	confirmed, err := m.runtime.Apply(d)
	if err != nil {
		return Proof{}, fmt.Errorf("apply runtime: %w", err)
	}
	if confirmed.Document != d || !label(confirmed.Digest) {
		return Proof{}, ErrUnconfirmed
	}
	p := Proof{Confirmation: confirmed, VerifiedAt: time.Now().UTC()}
	next := m.state
	next.Owner.Applied = p
	if err := m.commit(next); err != nil {
		return Proof{}, err
	}
	m.live = true
	return p, nil
}

// Fence retires the exact possible owner. First, persist a local apply block,
// then ask the adapter for a fresh, complete fence. Uncertainty leaves the old
// owner in place (and blocked) even when some runtime effects already happened.
func (m *Machine) Fence(scope Scope) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.usable(); err != nil {
		return err
	}
	if scope == (Scope{}) {
		return ErrInvalid
	}
	if m.state.LastFence.Scope == scope {
		return nil
	}
	if m.state.Owner.Scope != scope {
		return ErrScope
	}
	if !m.state.Owner.Retiring {
		next := m.state
		next.Owner.Retiring = true
		if err := m.commit(next); err != nil {
			return err
		}
	}
	m.pending, m.live = Attempt{}, false
	p, err := m.runtime.Fence(scope)
	if err != nil {
		return fmt.Errorf("fence runtime: %w", err)
	}
	if !p.complete(scope) {
		return ErrUnconfirmed
	}
	next := m.state
	next.Owner, next.LastFence = slot{}, p
	return m.commit(next)
}

func (p FenceEvidence) complete(s Scope) bool {
	return p.Scope == s && p.Stopped && p.Revoked && p.RestartBlocked
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (s Scope) valid() bool {
	return uuid.MatchString(s.NodeID) && uuid.MatchString(s.ChainID) && uuid.MatchString(s.AssignmentID) &&
		uuid.MatchString(s.Incarnation) && counter(s.Generation)
}

func (d Document) valid() bool {
	return d.Scope.valid() && uuid.MatchString(d.OperationID) && counter(d.TopologyRevision) &&
		counter(d.DocumentRevision) && label(d.Artifact)
}

func counter(s string) bool {
	if len(s) == 0 || len(s) > 128 || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compare(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

func label(s string) bool {
	return len(s) <= 128 && strings.TrimSpace(s) != "" && utf8.ValidString(s)
}
