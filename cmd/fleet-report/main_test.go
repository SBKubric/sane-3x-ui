//go:build linux && !android

package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const fixtureNode = "d0000000-0000-4000-8000-000000000003"

func TestParseArgs(t *testing.T) {
	valid := reportArgs("/private/fixture", "https://127.0.0.1:65535")
	if got, ok := parseArgs(valid); !ok || got != (options{valid[1], valid[3], valid[5]}) {
		t.Fatal("valid arguments were rejected or modified")
	}
	for _, tc := range []struct {
		name, value string
		index       int
	}{
		{"equals-flag", "--lab-dir=/private/fixture", 0},
		{"duplicate-flag", "--lab-dir", 2},
		{"dot-dot", "/private/fixture/../other", 1},
		{"missing-port", "https://127.0.0.1", 3},
		{"zero-port", "https://127.0.0.1:0", 3},
		{"port-overflow", "https://127.0.0.1:65536", 3},
		{"other-loopback-ip", "https://127.0.0.2:1", 3},
		{"ipv6-loopback", "https://[::1]:1", 3},
		{"hostname", "https://localhost:1", 3},
		{"unencrypted-origin", "http://127.0.0.1:1", 3},
		{"origin-path", "https://127.0.0.1:1/", 3},
		{"origin-fragment", "https://127.0.0.1:1#", 3},
		{"origin-query", "https://127.0.0.1:1?", 3},
		{"uppercase-node", "D0000000-0000-4000-8000-000000000003", 5},
		{"invalid-node-variant", "d0000000-0000-4000-7000-000000000003", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string(nil), valid...)
			args[tc.index] = tc.value
			if _, ok := parseArgs(args); ok {
				t.Fatal("invalid arguments were accepted")
			}
		})
	}
}

func TestExecutableRejectsInvalidArguments(t *testing.T) {
	bin := buildReport(t)
	for _, tc := range []struct {
		name      string
		arguments []string
	}{
		{"missing", nil},
		{"relative-directory", []string{"--lab-dir", "fixture-private-marker", "--origin", "https://127.0.0.1:1", "--node", fixtureNode}},
		{"invalid-origin", []string{"--lab-dir", "/fixture-private-marker", "--origin", "https://fixture-private-marker@127.0.0.1:1", "--node", fixtureNode}},
		{"invalid-node", []string{"--lab-dir", "/fixture-private-marker", "--origin", "https://127.0.0.1:1", "--node", "fixture-private-marker"}},
		{"unknown-flag", []string{"--lab-dir", "/fixture-private-marker", "--origin", "https://127.0.0.1:1", "--token", "fixture-private-marker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertReportProcess(t, bin, nil, tc.arguments, 2, "", "fleet-report: invalid arguments\n")
		})
	}
}

func buildReport(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fleet-report")
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-mod=readonly", "-p", "1", "-o", bin, ".")
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local")
	if output, err := cmd.CombinedOutput(); err != nil {
		if bytes.Contains(output, []byte("no non-test Go files")) {
			t.Fatal("the fleet-report executable does not exist")
		}
		t.Fatal("could not build the fleet-report executable")
	}
	return bin
}

func assertReportProcess(t *testing.T, bin string, env, args []string, wantCode int, wantStdout, wantStderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append([]string{}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_ = cmd.Run()
	if ctx.Err() != nil || cmd.ProcessState == nil {
		t.Fatal("report process did not complete")
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode || stdout.String() != wantStdout || stderr.String() != wantStderr {
		// The mismatch itself may contain fixture paths or inputs; do not dump it.
		t.Fatalf("exit code = %d, want %d; stdout matches = %t; stderr matches = %t", code, wantCode, stdout.String() == wantStdout, stderr.String() == wantStderr)
	}
}
