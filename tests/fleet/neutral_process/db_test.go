//go:build fleet_neutral_process

package main

import (
	"strings"
	"testing"
)

func TestDBMutationRejectsUnsafeFingerprintBeforeSQL(t *testing.T) {
	for _, bad := range []string{"", strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("A", 64), strings.Repeat("a", 62) + "';"} {
		if _, err := fixtureRow(bad); err == nil {
			t.Fatal("accepted a noncanonical SQL fingerprint")
		}
	}
	if _, err := fixtureRow(strings.Repeat("ab", 32)); err != nil {
		t.Fatal("canonical fingerprint should be accepted")
	}
}

func TestDBMutationSQLGuardsEmptyInsertAndScopesRevocationAndCleanup(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	row, err := fixtureRow(fingerprint)
	if err != nil {
		t.Fatal("fixture row rejected")
	}
	insert, revoke, cleanup := row.insertSQL(), row.revokeSQL(), row.cleanupSQL()
	for name, tc := range map[string]struct {
		sql  string
		want []string
	}{
		"insert":  {insert, []string{"LOCK TABLE fleet_core.node IN SHARE ROW EXCLUSIVE MODE;", "'PENDING_APPROVAL', 1, TRUE", "WHERE NOT EXISTS (SELECT 1 FROM fleet_core.node)", "'" + nodeID + "'", "'" + incarnation + "'", "'" + generation + "'", "'" + fingerprint + "'"}},
		"revoke":  {revoke, []string{"UPDATE fleet_core.node SET active = FALSE, revision = revision + 1 WHERE", "id = '" + nodeID + "'", "enrolled_fingerprint = '" + fingerprint + "'", "current_fingerprint = '" + fingerprint + "'", "active = TRUE", "revision = 1"}},
		"cleanup": {cleanup, []string{"DELETE FROM fleet_core.node WHERE", "id = '" + nodeID + "'", "enrolled_fingerprint = '" + fingerprint + "'", "enrolled_incarnation = '" + incarnation + "'"}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, want := range tc.want {
				if !strings.Contains(tc.sql, want) {
					t.Fatal("fixture SQL is missing a required write fence")
				}
			}
			if len(tc.sql) == 0 || !strings.HasPrefix(tc.sql, "BEGIN;\nSET LOCAL synchronous_commit = on;\n") || !strings.HasSuffix(tc.sql, "COMMIT;\n") {
				t.Fatal("mutation is not enclosed in a synchronous commit")
			}
			guarded := guardedSQL(tc.sql)
			if i := strings.Index(guarded, "\\if :safe_lab\n"); i < 0 || i > strings.Index(guarded, "BEGIN;") || !strings.HasSuffix(guarded, "\\endif\n") {
				t.Fatal("mutation is not guarded in its DB session")
			}
		})
	}
}
