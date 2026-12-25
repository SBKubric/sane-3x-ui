package migrations

import (
	"cmp"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestReservationsMatchC0(t *testing.T) {
	raw, err := os.ReadFile("../contracts/v1/ownership.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Postgres []reservation
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(contract.Postgres, func(a, b reservation) int { return cmp.Compare(a.First, b.First) })
	if !slices.Equal(reservations[:], contract.Postgres) {
		t.Fatalf("registrar reservations = %+v, C0 = %+v", reservations, contract.Postgres)
	}
}

func TestPlanRejectsInvalidRegistration(t *testing.T) {
	core := Migration{1, "E02", "fleet/internal/control", "fleet_core", "SELECT 1;"}
	for _, tc := range []struct {
		name string
		edit func(*Migration)
		want string
	}{
		{"zero", func(m *Migration) { m.Version = 0 }, "unreserved version"},
		{"negative", func(m *Migration) { m.Version = -1 }, "unreserved version"},
		{"above reserved ranges", func(m *Migration) { m.Version = 500 }, "unreserved version"},
		{"neighbor range", func(m *Migration) { m.Version = 100 }, "owner"},
		{"unknown owner", func(m *Migration) { m.Owner = "E99" }, "owner"},
		{"wrong authoring package", func(m *Migration) { m.Package = "fleet/internal/topology" }, "package"},
		{"wrong schema", func(m *Migration) { m.Schema = "fleet_topology" }, "schema"},
		{"whitespace SQL", func(m *Migration) { m.SQL = "	\r\n " }, "empty SQL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := core
			tc.edit(&entry)
			plan, err := Plan(entry)
			if plan != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Plan = %v, %v; want no plan and error containing %q", plan, err, tc.want)
			}
		})
	}
}

func TestPlanRejectsDuplicateVersionBeforeCheckingOwners(t *testing.T) {
	core := Migration{1, "E02", "fleet/internal/control", "fleet_core", "SELECT 1;"}
	other := Migration{1, "E04", "fleet/internal/topology", "fleet_topology", "SELECT 2;"}
	for _, entries := range [][]Migration{{core, core}, {core, other}, {other, core}} {
		plan, err := Plan(entries...)
		if plan != nil || err == nil || err.Error() != "duplicate migration version 1" {
			t.Fatalf("Plan = %v, %v; want duplicate migration version 1", plan, err)
		}
	}
}

func TestPlanOrdersInclusiveReservations(t *testing.T) {
	entries := []Migration{
		{499, "F00", "fleet/internal/finance", "fleet_finance", "SELECT 1;"},
		{100, "E04", "fleet/internal/topology", "fleet_topology", "SELECT 1;"},
		{1, "E02", "fleet/internal/control", "fleet_core", "SELECT 1;"},
		{399, "E08", "fleet/internal/feed", "fleet_feed", "SELECT 1;"},
		{200, "E07", "fleet/internal/accounting", "fleet_accounting", "SELECT 1;"},
		{99, "E02", "fleet/internal/control", "fleet_core", "SELECT 1;"},
		{199, "E04", "fleet/internal/topology", "fleet_topology", "SELECT 1;"},
		{299, "E07", "fleet/internal/accounting", "fleet_accounting", "SELECT 1;"},
		{300, "E08", "fleet/internal/feed", "fleet_feed", "SELECT 1;"},
		{400, "F00", "fleet/internal/finance", "fleet_finance", "SELECT 1;"},
	}
	original := slices.Clone(entries)
	want := []int{1, 99, 100, 199, 200, 299, 300, 399, 400, 499}
	for range 2 {
		plan, err := Plan(entries...)
		if err != nil {
			t.Fatal(err)
		}
		var versions []int
		for _, entry := range plan {
			versions = append(versions, entry.Version)
		}
		if !slices.Equal(versions, want) {
			t.Fatalf("versions = %v, want %v", versions, want)
		}
		if !slices.Equal(entries, original) {
			t.Fatal("Plan modified the input")
		}
		plan[0].Version = 0
	}
}
