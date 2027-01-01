package migrations

import (
	"os"
	"strings"
	"testing"
)

func TestRegisteredBootstrapSQL(t *testing.T) {
	plan := registeredBootstrapPlan(t)
	want := []struct {
		version int
		path    string
	}{
		{1, "e02/0001_create_fleet_core.sql"},
		{2, "e02/0002_create_operation_log.sql"},
		{3, "e02/0003_neutral_enrollment.sql"},
		{4, "e02/0004_subscription_catalog.sql"},
		{5, "e02/0005_single_subscription.sql"},
		{200, "e07/0200_create_accounting.sql"},
		{201, "e07/0201_usage.sql"},
		{202, "e07/0202_unlimited_usage.sql"},
		{203, "e07/0203_reconcile.sql"},
		{300, "e08/0300_published_projection.sql"},
		{301, "e08/0301_published_usage.sql"},
		{302, "e08/0302_bearer_directory.sql"},
		{303, "e08/0303_published_sealed.sql"},
		{304, "e08/0304_owner_checkpoint.sql"},
	}
	if len(plan) != len(want) {
		t.Fatalf("got %d registrations; want %d including E02 0004, E02 0005 and E08 0300, 0301, 0302, 0303 and 0304", len(plan), len(want))
	}
	if len(want) != 14 {
		t.Fatalf("expected exactly fourteen registrations, have %d expectations", len(want))
	}
	for i, entry := range want {
		data, err := os.ReadFile(entry.path)
		if err != nil {
			t.Fatal(err)
		}
		expected := Migration{entry.version, "E02", "fleet/internal/control", "fleet_core", string(data)}
		if entry.version >= 200 {
			expected = Migration{entry.version, "E07", "fleet/internal/accounting", "fleet_accounting", string(data)}
		}
		if entry.version == 300 || entry.version == 301 || entry.version == 302 || entry.version == 303 || entry.version == 304 {
			expected = Migration{entry.version, "E08", "fleet/internal/feed", "fleet_feed", string(data)}
		}
		if plan[i] != expected {
			t.Fatalf("expected exact registration for %s at offset %d", entry.path, i)
		}
	}
	candidate, err := os.ReadFile("../internal/accounting/pgstore/testdata/0202_unlimited_usage.candidate.sql")
	if err != nil || plan[7].SQL != string(candidate) {
		t.Fatalf("registered 0202 must match the E07 candidate byte for byte: %v", err)
	}
	sql, err := RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sql, "BEGIN ISOLATION LEVEL READ COMMITTED;\n") || !strings.HasSuffix(sql, "\nCOMMIT;\n") {
		t.Fatal("expected one explicit READ COMMITTED transaction")
	}
	if !strings.Contains(sql, "fleet_core.schema_migrations") {
		t.Fatal("missing fleet_core bookkeeping")
	}
	last := -1
	for _, migration := range plan {
		offset := strings.Index(sql, migration.SQL)
		if offset <= last || strings.Count(sql, migration.SQL) != 1 {
			t.Fatalf("expected migration %04d exactly once in version order", migration.Version)
		}
		last = offset
	}
	if again, err := RegisteredBootstrapSQL(); err != nil || again != sql {
		t.Fatalf("render is not deterministic: %v", err)
	}
}

func TestBootstrapUsageRequiresAccountingBase(t *testing.T) {
	plan := registeredBootstrapPlan(t)
	core := plan[0]
	base := Migration{200, "E07", "fleet/internal/accounting", "fleet_accounting", createAccountingSQL}
	usage := Migration{201, "E07", "fleet/internal/accounting", "fleet_accounting", "SELECT 201;"}
	if sql, err := renderBootstrapSQL([]Migration{core, base, usage}); err != nil || strings.Count(sql, usage.SQL) != 1 || strings.Index(sql, base.SQL) < 0 || strings.Index(sql, usage.SQL) < strings.Index(sql, base.SQL) {
		t.Fatalf("expected ordered 0200 then 0201: %v", err)
	}
	other := usage
	other.Version = 203
	foreign := usage
	foreign.Package = "fleet/internal/control"
	for _, bad := range [][]Migration{{core, usage}, {core, base, other}, {core, base, foreign}} {
		if sql, err := renderBootstrapSQL(bad); sql != "" || err == nil {
			t.Fatal("accepted missing prerequisite, unregistered slot or wrong owner package")
		}
	}
}

func TestBootstrapUnlimitedRequiresAccountingAndUsage(t *testing.T) {
	core := registeredBootstrapPlan(t)[0]
	base := Migration{200, "E07", "fleet/internal/accounting", "fleet_accounting", "SELECT 200;"}
	usage := base
	usage.Version, usage.SQL = 201, "SELECT 201;"
	unlimited := base
	unlimited.Version, unlimited.SQL = 202, "SELECT 202;"
	other := unlimited
	other.Version, other.SQL = 204, "SELECT 204;"
	foreign := unlimited
	foreign.Owner = "E02"

	t.Run("both prerequisites", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, base, usage, unlimited})
		if err != nil {
			t.Fatalf("expected ordered 0200, 0201, 0202: %v", err)
		}
		b, u, next := strings.Index(sql, base.SQL), strings.Index(sql, usage.SQL), strings.Index(sql, unlimited.SQL)
		if b < 0 || u <= b || next <= u || strings.Count(sql, unlimited.SQL) != 1 {
			t.Fatal("expected 0202 exactly once after both prerequisites")
		}
	})
	for _, tc := range []struct {
		name string
		plan []Migration
	}{
		{"neither prerequisite", []Migration{core, unlimited}},
		{"missing 0201", []Migration{core, base, unlimited}},
		{"missing 0200", []Migration{core, usage, unlimited}},
		{"wrong owner", []Migration{core, base, usage, foreign}},
		{"unregistered 0204", []Migration{core, base, usage, unlimited, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sql, err := renderBootstrapSQL(tc.plan); sql != "" || err == nil || !strings.Contains(err.Error(), "outside fleet_core") {
				t.Fatalf("render = %q, %v; want no SQL and a bootstrap order or ownership error", sql, err)
			}
		})
	}
}

func TestBootstrapReconcileOrder(t *testing.T) {
	core := registeredBootstrapPlan(t)[0]
	base := Migration{200, "E07", "fleet/internal/accounting", "fleet_accounting", "SELECT 200;"}
	usage, unlimited, reconcile, other := base, base, base, base
	usage.Version, usage.SQL = 201, "SELECT 201;"
	unlimited.Version, unlimited.SQL = 202, "SELECT 202;"
	reconcile.Version, reconcile.SQL = 203, "SELECT 203;"
	other.Version, other.SQL = 204, "SELECT 204;"
	foreign := reconcile
	foreign.Owner = "E02"
	t.Run("ordered", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, base, usage, unlimited, reconcile})
		if err != nil || strings.Count(sql, reconcile.SQL) != 1 || strings.Index(sql, unlimited.SQL) < 0 ||
			strings.Index(sql, reconcile.SQL) <= strings.Index(sql, unlimited.SQL) {
			t.Fatalf("expected 0203 exactly once after 0202: %v", err)
		}
	})
	for _, tc := range []struct {
		name string
		plan []Migration
	}{
		{"missing 0200", []Migration{core, usage, unlimited, reconcile}},
		{"missing 0201", []Migration{core, base, unlimited, reconcile}},
		{"missing 0202", []Migration{core, base, usage, reconcile}},
		{"misordered", []Migration{core, base, usage, reconcile, unlimited}},
		{"wrong owner", []Migration{core, base, usage, unlimited, foreign}},
		{"unregistered 0204", []Migration{core, base, usage, unlimited, reconcile, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sql, err := renderBootstrapSQL(tc.plan); sql != "" || err == nil || !strings.Contains(err.Error(), "outside fleet_core") {
				t.Fatalf("unexpected bootstrap acceptance or error: %v", err)
			}
		})
	}
}

func TestBootstrapPublicationOptIn(t *testing.T) {
	core := registeredBootstrapPlan(t)[0]
	feed := Migration{300, "E08", "fleet/internal/feed", "fleet_feed", "SELECT 300;"}
	t.Run("exact 0300", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, feed})
		if err != nil || strings.Count(sql, feed.SQL) != 1 {
			t.Fatalf("expected E08 0300 exactly once: %v", err)
		}
	})
	usage, foreign, wrongPackage := feed, feed, feed
	usage.Version, usage.SQL = 301, "SELECT 301;"
	t.Run("exact 0300 then 0301", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, feed, usage})
		if err != nil || strings.Count(sql, usage.SQL) != 1 || strings.Index(sql, feed.SQL) < 0 || strings.Index(sql, usage.SQL) <= strings.Index(sql, feed.SQL) {
			t.Fatalf("expected E08 0301 exactly once after 0300: %v", err)
		}
	})
	bearer, wrongUsageOwner, wrongUsagePackage := usage, usage, usage
	bearer.Version, bearer.SQL = 302, "SELECT 302;"
	t.Run("exact 0300 then 0301 then 0302", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, feed, usage, bearer})
		f, u, b := strings.Index(sql, feed.SQL), strings.Index(sql, usage.SQL), strings.Index(sql, bearer.SQL)
		if err != nil || strings.Count(sql, bearer.SQL) != 1 || f < 0 || u <= f || b <= u {
			t.Fatalf("expected E08 0302 exactly once after 0300 and 0301: %v", err)
		}
	})
	sealed, next, wrongBearerOwner, wrongBearerPackage := bearer, bearer, bearer, bearer
	sealed.Version, sealed.SQL = 303, "SELECT 303;"
	next.Version, next.SQL = 304, "SELECT 304;"
	beyond, wrongCheckpointOwner, wrongCheckpointPackage := next, next, next
	beyond.Version, beyond.SQL = 305, "SELECT 305;"
	wrongCheckpointOwner.Owner = "E02"
	wrongCheckpointPackage.Package = "fleet/internal/control"
	wrongSealedOwner, wrongSealedPackage := sealed, sealed
	wrongSealedOwner.Owner = "E02"
	wrongSealedPackage.Package = "fleet/internal/control"
	t.Run("exact 0300 then 0301 then 0302 then 0303", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, feed, usage, bearer, sealed})
		f, u, b, s := strings.Index(sql, feed.SQL), strings.Index(sql, usage.SQL), strings.Index(sql, bearer.SQL), strings.Index(sql, sealed.SQL)
		if err != nil || strings.Count(sql, sealed.SQL) != 1 || f < 0 || u <= f || b <= u || s <= b {
			t.Fatalf("expected E08 0303 exactly once after 0300, 0301 and 0302: %v", err)
		}
	})
	t.Run("exact 0300 then 0301 then 0302 then 0303 then 0304", func(t *testing.T) {
		sql, err := renderBootstrapSQL([]Migration{core, feed, usage, bearer, sealed, next})
		s, c := strings.Index(sql, sealed.SQL), strings.Index(sql, next.SQL)
		if err != nil || strings.Count(sql, next.SQL) != 1 || s < 0 || c <= s {
			t.Fatalf("expected E08 0304 exactly once after 0300 through 0303: %v", err)
		}
	})
	wrongBearerOwner.Owner = "E02"
	wrongBearerPackage.Package = "fleet/internal/control"
	foreign.Owner = "E02"
	wrongPackage.Package = "fleet/internal/control"
	wrongUsageOwner.Owner = "E02"
	wrongUsagePackage.Package = "fleet/internal/control"
	for _, tc := range []struct {
		name string
		plan []Migration
	}{
		{"unregistered 0305", []Migration{core, feed, usage, bearer, sealed, next, beyond}},
		{"0305 without 0304", []Migration{core, feed, usage, bearer, sealed, beyond}},
		{"misordered 0304", []Migration{core, feed, usage, bearer, next, sealed}},
		{"0304 without 0300", []Migration{core, usage, bearer, sealed, next}},
		{"0304 without 0301 and 0302", []Migration{core, feed, sealed, next}},
		{"wrong 0304 owner", []Migration{core, feed, usage, bearer, sealed, wrongCheckpointOwner}},
		{"wrong 0304 package", []Migration{core, feed, usage, bearer, sealed, wrongCheckpointPackage}},
		{"0304 without 0303", []Migration{core, feed, usage, bearer, next}},
		{"0303 without 0302", []Migration{core, feed, usage, sealed}},
		{"0303 without 0301 and 0302", []Migration{core, feed, sealed}},
		{"0303 without 0300", []Migration{core, usage, bearer, sealed}},
		{"misordered 0303", []Migration{core, feed, usage, sealed, bearer}},
		{"wrong 0303 owner", []Migration{core, feed, usage, bearer, wrongSealedOwner}},
		{"wrong 0303 package", []Migration{core, feed, usage, bearer, wrongSealedPackage}},
		{"0302 without 0301", []Migration{core, feed, bearer}},
		{"0302 without 0300 and 0301", []Migration{core, bearer}},
		{"0302 without 0300", []Migration{core, usage, bearer}},
		{"misordered 0302", []Migration{core, feed, bearer, usage}},
		{"wrong 0302 owner", []Migration{core, feed, usage, wrongBearerOwner}},
		{"wrong 0302 package", []Migration{core, feed, usage, wrongBearerPackage}},
		{"only 0301", []Migration{core, usage}},
		{"0301 without 0300", []Migration{core, usage, sealed}},
		{"wrong owner", []Migration{core, foreign}},
		{"wrong package", []Migration{core, wrongPackage}},
		{"wrong 0301 owner", []Migration{core, feed, wrongUsageOwner}},
		{"wrong 0301 package", []Migration{core, feed, wrongUsagePackage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sql, err := renderBootstrapSQL(tc.plan); sql != "" || err == nil || !strings.Contains(err.Error(), "outside fleet_core") {
				t.Fatalf("render = %q, %v; want no SQL and a bootstrap error", sql, err)
			}
		})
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
		{"missing ledger prerequisite", []Migration{core, {201, "E07", "fleet/internal/accounting", "fleet_accounting", "SELECT 1;"}}, "outside fleet_core"},
		{"wrong accounting owner", []Migration{core, {200, "E02", "fleet/internal/control", "fleet_accounting", "SELECT 1;"}}, "outside fleet_core"},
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
