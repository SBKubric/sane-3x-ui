package migrations

import (
	"strings"
	"testing"
)

func TestRegisteredBootstrapSQL(t *testing.T) {
	sql, err := RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sql, "BEGIN ISOLATION LEVEL READ COMMITTED;\n") || !strings.HasSuffix(sql, "\nCOMMIT;\n") {
		t.Fatal("expected one explicit READ COMMITTED transaction")
	}
	if !strings.Contains(sql, createFleetCoreSQL) || !strings.Contains(sql, createOperationLogSQL) || !strings.Contains(sql, "fleet_core.schema_migrations") {
		t.Fatal("transaction must include registered 0001 and 0002 SQL and fleet_core bookkeeping")
	}
	if again, err := RegisteredBootstrapSQL(); err != nil || again != sql {
		t.Fatalf("render is not deterministic: %v", err)
	}
}

func TestBootstrapRenderRejectsUnsupportedPlans(t *testing.T) {
	core := registeredBootstrapPlan(t)[0]
	later := core
	later.Version = 2
	other := Migration{100, "E04", "fleet/internal/topology", "fleet_topology", "SELECT 1;"}
	for _, tc := range []struct {
		name string
		plan []Migration
		want string
	}{
		{"empty", nil, "requires migration 1"},
		{"no 0001", []Migration{later}, "requires migration 1"},
		{"outside core", []Migration{core, other}, "outside fleet_core"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sql, err := renderBootstrapSQL(tc.plan); sql != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("render = %q, %v; want no SQL and error containing %q", sql, err, tc.want)
			}
		})
	}
}

func registeredBootstrapPlan(t *testing.T) []Migration {
	t.Helper()
	plan, err := RegisteredPlan()
	if err != nil {
		t.Fatal(err)
	}
	return plan
}
