//go:build fleet_neutral_process

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnarmedRunStopsBeforeInputOrFixtureAccess(t *testing.T) {
	for _, marker := range []string{"", "0", "true", "1\n"} {
		t.Run(marker, func(t *testing.T) {
			err := run(context.Background(), []string{"relative", "invalid"}, marker)
			if err == nil || !strings.Contains(err.Error(), "FLEET_NEUTRAL_PROCESS_TEST=1") {
				t.Fatal("an inexact marker did not stop the run before checking its inputs")
			}
		})
	}
}

func TestArmedRunRejectsMissingInputsBeforeFixtureAccess(t *testing.T) {
	err := run(context.Background(), nil, "1")
	if err == nil || !strings.Contains(err.Error(), "two absolute executable paths") {
		t.Fatal("the missing inputs did not stop the run before fixture access")
	}
}

func TestExecutableInputsRequireDistinctAbsoluteRegularExecutables(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, mode); err != nil {
			t.Fatal("cannot create executable input fixture")
		}
		return p
	}
	server, report := write("server", 0700), write("report", 0700)
	if err := validateInputs([]string{server, report}); err != nil {
		t.Fatal("valid absolute executable inputs rejected")
	}
	for name, args := range map[string][]string{
		"missing": nil, "extra": {server, report, "extra"}, "relative": {"server", report},
		"directory": {dir, report}, "absent": {server, filepath.Join(dir, "absent")},
		"not-executable": {server, write("noexec", 0600)}, "same-file": {server, server},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateInputs(args); err == nil {
				t.Fatal("unsafe executable inputs accepted")
			}
		})
	}
}
