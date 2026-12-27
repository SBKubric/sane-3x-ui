//go:build linux

package assignment

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func readState(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	must(t, err)
	return b
}

func obstructCandidate(t *testing.T, dir string) func() {
	t.Helper()
	path := filepath.Join(dir, nextFile)
	must(t, os.Mkdir(path, 0o700))
	must(t, os.WriteFile(filepath.Join(path, "blocker"), []byte("fixture"), 0o600))
	return func() {
		t.Helper()
		must(t, os.RemoveAll(path))
	}
}

func TestFilesystemRefusalKeepsPriorReceiptAndNeverStartsUnjournaledOwner(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	prior := readState(t, dir)
	next := source
	next.DocumentRevision = "30"
	restore := obstructCandidate(t, dir)
	wantError(t, m.Receive(source.Scope, next), syscall.ENOTEMPTY)
	_, err := m.Prepare(source.Scope, next.Cursor())
	wantError(t, err, ErrStale)
	p, err := m.Apply(prepare(t, m, source))
	wantError(t, err, syscall.ENOTEMPTY)
	if p != (Proof{}) || r.applies != 0 || !bytes.Equal(readState(t, dir), prior) {
		t.Fatal("pre-rename failure changed authoritative bytes or started runtime")
	}
	restore()
	m = reopen(t, dir, m, r)
	c, ok := m.Cursor(source.Scope)
	if !ok || c != source.Cursor() {
		t.Fatal("old receipt not recoverable")
	}
	must(t, m.Receive(source.Scope, next))
	applied(t, m, next)
}

func TestRenameFailureRemovesCandidate(t *testing.T) {
	dir, m, r := setup(t)
	prior := readState(t, dir)
	path, saved := filepath.Join(dir, stateFile), filepath.Join(dir, "saved.json")
	must(t, os.Rename(path, saved))
	must(t, os.Mkdir(path, 0o700))
	// Root.Rename may reject the destination directory itself (EEXIST)
	// or let renameat reject the file-to-directory replacement (EISDIR).
	var link *os.LinkError
	stageErr := m.Stage(source.Scope)
	if !errors.As(stageErr, &link) || link.Old != nextFile || link.New != stateFile ||
		(!errors.Is(link.Err, syscall.EISDIR) && !errors.Is(link.Err, syscall.EEXIST)) {
		t.Fatalf("expected candidate rename onto a directory to fail, got %v", stageErr)
	}
	// A staged scope can be visible through Status before it has a cursor.
	status, statusErr := m.Status(source.Scope)
	wantError(t, statusErr, ErrScope)
	if status != (Status{}) {
		t.Fatal("rename failure exposed uncommitted status")
	}
	if _, ok := m.Cursor(source.Scope); ok || r.applies != 0 {
		t.Fatal("rename failure published a cursor or started runtime")
	}
	_, err := os.Stat(filepath.Join(dir, nextFile))
	wantError(t, err, fs.ErrNotExist)
	must(t, os.Remove(path))
	must(t, os.Rename(saved, path))
	if !bytes.Equal(readState(t, dir), prior) {
		t.Fatal("initial state was lost")
	}
	must(t, m.Stage(source.Scope))
}

func TestFailedProofWriteLeavesPossibleOwnerAcrossRestart(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	var restore func()
	r.confirm = func(d Document) Confirmation {
		restore = obstructCandidate(t, dir)
		return Confirmation{Document: d, Digest: "fixture-digest-a"}
	}
	p, err := m.Apply(prepare(t, m, source))
	wantError(t, err, syscall.ENOTEMPTY)
	if p != (Proof{}) || r.active[source.Scope] != source {
		t.Fatal("test must have runtime effects but no durable proof")
	}
	restore()
	r.confirm = nil
	m = reopen(t, dir, m, r)
	s, err := m.Status(source.Scope)
	must(t, err)
	if !s.Owner || s.AppliedDocumentRevision != "" || s.ReceivedDocumentRevision != "29" {
		t.Fatalf("uncertain owner was lost or proof was invented: %+v", s)
	}
	target := targetDocument()
	stage(t, m, target)
	_, err = m.Prepare(target.Scope, target.Cursor())
	wantError(t, err, ErrBlocked)
	applied(t, m, source)
	must(t, m.Fence(source.Scope))
	applied(t, m, target)
	if r.peak != 1 || r.applies != 3 {
		t.Fatalf("unexpected runtime overlap/retries: peak %d, applies %d", r.peak, r.applies)
	}
}

func TestFailedFenceCommitStillBlocksBothScopesAfterReopen(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	applied(t, m, source)
	target := targetDocument()
	stage(t, m, target)
	var restore func()
	r.fence = func(s Scope) FenceEvidence {
		restore = obstructCandidate(t, dir)
		return FenceEvidence{Scope: s, Stopped: true, Revoked: true, RestartBlocked: true}
	}
	wantError(t, m.Fence(source.Scope), syscall.ENOTEMPTY)
	if len(r.active) != 0 || !r.blocked[source.Scope] || !r.revoked[source.Scope] {
		t.Fatal("test did not fail after the runtime fence")
	}
	restore()
	m = reopen(t, dir, m, r)
	s, err := m.Status(source.Scope)
	must(t, err)
	if !s.Owner || !s.Retiring {
		t.Fatalf("failed fence advanced the durable milestone: %+v", s)
	}
	for _, d := range []Document{source, target} {
		_, err = m.Prepare(d.Scope, d.Cursor())
		wantError(t, err, ErrBlocked)
	}
	r.fence = nil
	must(t, m.Fence(source.Scope))
	m = reopen(t, dir, m, r)
	wantError(t, m.Stage(source.Scope), ErrStale)
	applied(t, m, target)
	if r.peak != 1 {
		t.Fatal("target overlapped the old owner")
	}
}

func TestDirectorySyncFailurePoisonsOpenWriter(t *testing.T) {
	dir, m, r := setup(t)
	stage(t, m, source)
	prior := readState(t, dir)
	// Rename really executes. Emulate EIO only at the subsequent directory sync.
	m.store.syncDir = func() error { return syscall.EIO }
	p, err := m.Apply(prepare(t, m, source))
	wantError(t, err, ErrUncertain)
	wantError(t, err, syscall.EIO)
	if p != (Proof{}) || r.applies != 0 || bytes.Equal(readState(t, dir), prior) {
		t.Fatal("expected real rename but no runtime until directory sync")
	}
	if _, ok := m.Cursor(source.Scope); ok {
		t.Fatal("cursor leaked from uncertain journal")
	}
	_, err = m.Prepare(source.Scope, source.Cursor())
	wantError(t, err, ErrUncertain)
	_, err = m.Status(source.Scope)
	wantError(t, err, ErrUncertain)
	wantError(t, m.Fence(source.Scope), ErrUncertain)
	m = reopen(t, dir, m, r)
	applied(t, m, source)
}

func TestJournalRefusesSecondWriterAndDamagedState(t *testing.T) {
	dir, m, r := setup(t)
	for _, name := range []string{lockFile, stateFile} {
		v, err := os.Lstat(filepath.Join(dir, name))
		must(t, err)
		if !v.Mode().IsRegular() || v.Mode().Perm() != 0o600 {
			t.Fatalf("journal entry %s not private and regular", name)
		}
	}
	other, err := Open(dir, source.Scope.NodeID, r)
	if other != nil {
		_ = other.Close()
		t.Fatal("second writer acquired the same journal")
	}
	wantError(t, err, syscall.EWOULDBLOCK)
	stage(t, m, source)
	wantError(t, m.Stage(targetDocument().Scope), ErrBlocked)
	must(t, m.Close())
	_, err = Open(dir, targetDocument().Scope.Incarnation, r)
	wantError(t, err, ErrScope)

	path := filepath.Join(dir, stateFile)
	good := readState(t, dir)
	for _, data := range [][]byte{
		[]byte("{\"Version\":1"),                   // torn
		bytes.Repeat([]byte("x"), maxStateBytes+1), // oversized
		bytes.Replace(good, []byte(`"HighGeneration":"8"`), []byte(`"HighGeneration":"7"`), 1),
		bytes.Replace(good, []byte(`"HighGeneration":"8"`), []byte(`"HighGeneration":"8","HighGeneration":"8"`), 1),
	} {
		if bytes.Equal(good, data) {
			t.Fatal("corruption fixture did not change bytes")
		}
		must(t, os.WriteFile(path, data, 0o600))
		if other, err := Open(dir, source.Scope.NodeID, r); err == nil {
			_ = other.Close()
			t.Fatal("damaged state reopened")
		}
	}
	must(t, os.Remove(path))
	// Even a complete orphan candidate cannot replace the authoritative snapshot.
	must(t, os.WriteFile(filepath.Join(dir, nextFile), good, 0o600))
	_, err = Open(dir, source.Scope.NodeID, r)
	wantError(t, err, fs.ErrNotExist)
	_, err = Create(dir, source.Scope.NodeID, r)
	wantError(t, err, fs.ErrExist)
	if len(r.active) != 0 || r.applies != 0 {
		t.Fatal("journal recovery unexpectedly called runtime")
	}
}
