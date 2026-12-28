package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
)

func TestPrintOnlyLabBootstrap(t *testing.T) {
	want, err := migrations.RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGHOST", "invalid-lab-host")
	var out, diagnostic bytes.Buffer
	if code := run([]string{"print-lab-bootstrap"}, &out, &diagnostic); code != 0 || out.String() != want || diagnostic.Len() != 0 {
		t.Fatalf("print-only exit=%d bytes=%d", code, out.Len())
	}
	if code := run([]string{"print-lab-bootstrap"}, io.Discard, io.Discard); code != 0 {
		t.Fatal(code)
	}
	if code := run([]string{"print-lab-bootstrap"}, failWriter{}, &diagnostic); code != 1 || strings.Contains(diagnostic.String(), "private") {
		t.Fatal("write failure not handled safely")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestLabMissingConfigNeverListens(t *testing.T) {
	var out, diag bytes.Buffer
	marker := "private-config-marker"
	args := []string{"serve", "--lab-dir", filepath.Join(t.TempDir(), marker)}
	if code := run(args, &out, &diag); code != 1 || out.Len() != 0 || diag.Len() == 0 || strings.Contains(diag.String(), marker) {
		t.Fatalf("invalid startup result: code=%d, stdout length=%d", code, out.Len())
	}
}
