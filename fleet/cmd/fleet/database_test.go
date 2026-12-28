package main

import (
	"testing"
	"time"

	"github.com/lib/pq"
)

func TestNeutralConnectionIgnoresHostDefaults(t *testing.T) {
	for _, k := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGDATABASE", "PGPASSWORD", "PGPASSFILE", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGSSLMODE"} {
		t.Setenv(k, "fixture-not-trusted")
	}
	c := connectionConfig()
	if c.Host != "/var/run/postgresql" || c.Hostaddr.IsValid() || c.Port != 5432 || c.Database != "fleet_neutral_lab" || c.User != "fleet_neutral" || c.Passfile != "/dev/null/pgpass-disabled" || c.Password != "" || c.Options != "" || len(c.Multi) != 0 || c.SSLMode != pq.SSLModeDisable || c.ConnectTimeout <= 0 || c.ConnectTimeout > 3*time.Second {
		t.Fatal("database defaults or ambient input changed fixed local lab settings")
	}
	if c.Runtime["search_path"] != "pg_catalog,pg_temp" || c.Runtime["statement_timeout"] == "" || c.Runtime["lock_timeout"] == "" {
		t.Fatal("missing session boundaries")
	}
}
