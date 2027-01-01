package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCheckMigrationsPrintsOfflineResult(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"check-migrations"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 || stdout.String() != "0001 E02 fleet_core\n0002 E02 fleet_core\n0003 E02 fleet_core\n0004 E02 fleet_core\n0005 E02 fleet_core\n0200 E07 fleet_accounting\n0201 E07 fleet_accounting\n0202 E07 fleet_accounting\n0203 E07 fleet_accounting\n0300 E08 fleet_feed\n0301 E08 fleet_feed\n0302 E08 fleet_feed\n0303 E08 fleet_feed\n0304 E08 fleet_feed\nmigration registrations validated offline: 14 (SQL not executed)\n" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, &stdout, &stderr)
	}
}

func TestCLIRejectsImplicitStartupAndUnknownArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
		text string
	}{
		{"no command", nil, 2, "usage:"},
		{"no implicit serve", []string{"serve"}, 2, "usage:"},
		{"relative lab directory", []string{"serve", "--lab-dir", "confidential-probe"}, 2, "usage:"},
		{"empty lab directory", []string{"serve", "--lab-dir", ""}, 2, "usage:"},
		{"no extra serve flags", []string{"serve", "--lab-dir", "/private", "--public"}, 2, "usage:"},
		{"no implicit migration", []string{"print-lab-bootstrap", "--apply"}, 2, "usage:"},
		{"no listen flag", []string{"serve", "--listen=0.0.0.0:443"}, 2, "usage:"},
		{"no extra options", []string{"check-migrations", "--apply"}, 2, "usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr)
			if code != tc.code || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.text) {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, &stdout, &stderr)
			}
		})
	}
}
