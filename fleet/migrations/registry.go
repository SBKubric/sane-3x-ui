// Package migrations owns the offline registration of fleet PostgreSQL migrations.
package migrations

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// Migration is trusted, reviewed source, not a manifest accepted from clients.
// Package is the authoring path relative to the repository root.
type Migration struct {
	Version int
	Owner   string
	Package string
	Schema  string
	SQL     string
}

type reservation struct {
	Owner   string
	Package string
	Schema  string
	First   int
	Last    int
}

// TestReservationsMatchC0 checks this compiled allowlist against the C0
// ownership manifest. No working tree or mutable manifest is needed at runtime.
var reservations = [...]reservation{
	{"E02", "fleet/internal/control", "fleet_core", 1, 99},
	{"E04", "fleet/internal/topology", "fleet_topology", 100, 199},
	{"E07", "fleet/internal/accounting", "fleet_accounting", 200, 299},
	{"E08", "fleet/internal/feed", "fleet_feed", 300, 399},
	{"F00", "fleet/internal/finance", "fleet_finance", 400, 499},
}

// Plan checks registration metadata and returns a numerically ordered copy of
// the input. Gaps are allowed; duplicate versions are global errors. It does
// not interpret or execute PostgreSQL statements.
func Plan(entries ...Migration) ([]Migration, error) {
	plan := slices.Clone(entries)
	slices.SortFunc(plan, func(a, b Migration) int { return cmp.Compare(a.Version, b.Version) })
	for i, m := range plan {
		if i+1 < len(plan) && m.Version == plan[i+1].Version {
			return nil, fmt.Errorf("duplicate migration version %d", m.Version)
		}
		if err := validate(m); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func validate(m Migration) error {
	for _, r := range reservations {
		if m.Version < r.First || m.Version > r.Last {
			continue
		}
		switch {
		case m.Owner != r.Owner:
			return fmt.Errorf("migration %d: owner must be %s", m.Version, r.Owner)
		case m.Package != r.Package:
			return fmt.Errorf("migration %d: package must be %s", m.Version, r.Package)
		case m.Schema != r.Schema:
			return fmt.Errorf("migration %d: schema must be %s", m.Version, r.Schema)
		case strings.TrimSpace(m.SQL) == "":
			return fmt.Errorf("migration %d: empty SQL", m.Version)
		default:
			return nil
		}
	}
	return fmt.Errorf("unreserved version %d", m.Version)
}
