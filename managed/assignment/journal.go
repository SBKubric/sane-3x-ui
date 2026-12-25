package assignment

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

const (
	journalVersion = 1
	stateFile      = "assignment.json"
	nextFile       = "assignment.next"
	lockFile       = "assignment.lock"
	maxStateBytes  = 16 << 10
)

type slot struct {
	Scope    Scope
	Document Document
	Applied  Proof
	Retiring bool
}

type diskState struct {
	Version        int
	NodeID         string
	HighGeneration string
	Owner, Staged  slot
	LastFence      FenceEvidence
}

func (s *diskState) lookup(scope Scope) (*slot, bool) {
	switch {
	case scope == (Scope{}):
		return nil, false
	case scope == s.Owner.Scope:
		return &s.Owner, true
	case scope == s.Staged.Scope:
		return &s.Staged, false
	default:
		return nil, false
	}
}

func (s diskState) valid() bool {
	if s.Version != journalVersion || !uuid.MatchString(s.NodeID) ||
		(s.HighGeneration != "" && !counter(s.HighGeneration)) ||
		!s.validSlot(s.Owner) || !s.validSlot(s.Staged) {
		return false
	}
	if s.Staged.Retiring || s.Staged.Applied != (Proof{}) ||
		(s.Owner != (slot{}) && s.Owner.Document == (Document{})) {
		return false
	}
	last := s.LastFence.Scope
	if s.LastFence != (FenceEvidence{}) && (!last.valid() || last.NodeID != s.NodeID || !s.LastFence.complete(last)) {
		return false
	}
	gen := last.Generation
	for _, x := range [...]slot{s.Owner, s.Staged} {
		if x == (slot{}) {
			continue
		}
		if compare(x.Scope.Generation, gen) <= 0 {
			return false
		}
		gen = x.Scope.Generation
	}
	return gen == s.HighGeneration
}

func (s diskState) validSlot(x slot) bool {
	if x == (slot{}) {
		return true
	}
	if !x.Scope.valid() || s.NodeID != x.Scope.NodeID || compare(x.Scope.Generation, s.HighGeneration) > 0 {
		return false
	}
	d, a := x.Document, x.Applied
	if d != (Document{}) && (!d.valid() || d.Scope != x.Scope) {
		return false
	}
	if a == (Proof{}) {
		return true
	}
	return a.Document.valid() && a.Document.Scope == x.Scope && label(a.Digest) && !a.VerifiedAt.IsZero() &&
		compare(a.Document.DocumentRevision, d.DocumentRevision) <= 0 && compare(a.Document.TopologyRevision, d.TopologyRevision) <= 0 &&
		(a.Document.DocumentRevision != d.DocumentRevision || a.Document == d)
}

// A trusted, private local directory is required. File names never contain
// scope identifiers. Hold the lock file descriptor (not the JSON inode, which
// is replaced on each commit) for the full lifetime of the journal.
type journal struct {
	root      *os.Root
	lock, dir *os.File
	syncDir   func() error
	uncertain bool
}

func openJournal(path, nodeID string, create bool) (_ *journal, _ diskState, err error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, diskState{}, err
	}
	j := &journal{root: root}
	defer func() {
		if err != nil {
			_ = j.close()
		}
	}()

	j.dir, err = root.Open(".")
	if err != nil {
		return nil, diskState{}, err
	}
	info, err := j.dir.Stat()
	if err != nil {
		return nil, diskState{}, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, diskState{}, fmt.Errorf("state directory must have mode 0700: %w", ErrInvalid)
	}
	j.syncDir = j.dir.Sync

	flags := os.O_RDWR
	if create {
		if _, e := root.Lstat(stateFile); !errors.Is(e, fs.ErrNotExist) {
			return nil, diskState{}, fmt.Errorf("state must not exist at initialization: %w", ErrInvalid)
		}
		flags |= os.O_CREATE | os.O_EXCL
	} else if err := checkPrivateFile(root, lockFile); err != nil {
		return nil, diskState{}, err
	}
	j.lock, err = root.OpenFile(lockFile, flags, 0o600)
	if err != nil {
		return nil, diskState{}, err
	}
	if err := lockExclusive(j.lock); err != nil {
		return nil, diskState{}, fmt.Errorf("lock assignment journal: %w", err)
	}
	if create {
		s := diskState{Version: journalVersion, NodeID: nodeID}
		if err := j.save(s); err != nil {
			return nil, diskState{}, err
		}
		return j, s, nil
	}

	s, err := j.load()
	if err != nil {
		return nil, diskState{}, err
	}
	if s.NodeID != nodeID {
		return nil, diskState{}, ErrScope
	}
	// The predecessor may have crashed after rename but before directory sync.
	// Reestablish durability of the snapshot we actually loaded before issuing
	// tickets; a visible owner/receipt is not sufficient by itself.
	if err := j.syncDir(); err != nil {
		return nil, diskState{}, fmt.Errorf("sync recovered journal directory: %w", errors.Join(ErrUncertain, err))
	}
	return j, s, nil
}

func (j *journal) close() error {
	var err error
	if j.lock != nil {
		err = j.lock.Close() // closing the descriptor releases the advisory lock
	}
	if j.dir != nil {
		err = errors.Join(err, j.dir.Close())
	}
	return errors.Join(err, j.root.Close())
}

func checkPrivateFile(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return fmt.Errorf("%s must be a regular mode-0600 file: %w", name, ErrInvalid)
	}
	return nil
}

func (j *journal) load() (diskState, error) {
	var s diskState
	if err := checkPrivateFile(j.root, stateFile); err != nil {
		return s, err
	}
	f, err := j.root.Open(stateFile)
	if err != nil {
		return s, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return s, err
	}
	if len(data) > maxStateBytes {
		return s, fmt.Errorf("assignment state exceeds limit: %w", ErrInvalid)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("decode assignment state: %w", err)
	}
	// The journal is an internal format. Canonical encoding detects missing,
	// unknown or duplicate members (including otherwise valid truncated state).
	canonical, err := encodeState(s)
	if err != nil {
		return s, err
	}
	if !bytes.Equal(data, canonical) {
		return s, fmt.Errorf("noncanonical assignment state: %w", ErrInvalid)
	}
	return s, nil
}

func encodeState(s diskState) ([]byte, error) {
	if !s.valid() {
		return nil, fmt.Errorf("invalid assignment journal state: %w", ErrInvalid)
	}
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(data) >= maxStateBytes {
		return nil, fmt.Errorf("assignment state exceeds limit: %w", ErrInvalid)
	}
	return append(data, '\n'), nil
}

func (j *journal) save(s diskState) error {
	data, err := encodeState(s)
	if err != nil {
		return err
	}
	// A crash can leave a candidate. It is never a recovery input. One fixed
	// scratch name keeps this bounded, with exclusive access via the lock.
	if err := j.root.Remove(nextFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clear previous journal candidate: %w", err)
	}
	f, err := j.root.OpenFile(nextFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create journal candidate: %w", err)
	}
	defer j.root.Remove(nextFile)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write journal candidate: %w", err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("sync journal candidate: %w", err)
	}
	if err := j.root.Rename(nextFile, stateFile); err != nil {
		return fmt.Errorf("rename journal candidate: %w", err)
	}
	if err := j.syncDir(); err != nil {
		j.uncertain = true
		return fmt.Errorf("sync journal directory: %w", errors.Join(ErrUncertain, err))
	}
	return nil
}
