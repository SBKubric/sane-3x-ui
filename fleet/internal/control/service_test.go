package control

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServiceLoadsCoreBootstrapAndOperationLog(t *testing.T) {
	svc, err := New()
	if err != nil {
		t.Fatal(err)
	}
	plan := svc.MigrationPlan()
	if len(plan) != 14 {
		t.Fatalf("got %d registrations; want core, operations, enrollment, subscription catalog, single subscription, accounting, usage, unlimited usage, reconciliation, publication, published usage, bearer directory, published sealed and owner checkpoint", len(plan))
	}
	for i, version := range []int{300, 301, 302, 303, 304} {
		if m := plan[9+i]; m.Version != version || m.Owner != "E08" || m.Package != "fleet/internal/feed" || m.Schema != "fleet_feed" {
			t.Fatalf("unexpected E08 registration at offset %d", 9+i)
		}
	}
	for i, m := range plan[5:9] {
		if m.Version != 200+i || m.Owner != "E07" || m.Package != "fleet/internal/accounting" || m.Schema != "fleet_accounting" {
			t.Fatalf("unexpected accounting registration at offset %d", i)
		}
	}
	for i, m := range plan[:5] {
		if m.Version != i+1 || m.Owner != "E02" || m.Package != "fleet/internal/control" || m.Schema != "fleet_core" {
			t.Fatalf("unexpected registration at position %d: %d %s %s %s", i, m.Version, m.Owner, m.Package, m.Schema)
		}
	}
	if strings.TrimSpace(plan[0].SQL) != "CREATE SCHEMA fleet_core;" {
		t.Fatal("unexpected schema bootstrap")
	}
	for _, table := range []string{"operation", "audit", "outbox"} {
		if !strings.Contains(plan[1].SQL, "CREATE TABLE fleet_core."+table+" (") {
			t.Fatalf("operation log migration lacks %s table", table)
		}
	}
	for i := range plan {
		plan[i].Version = 0
	}
	actual := svc.MigrationPlan()
	for i, want := range []int{1, 2, 3, 4, 5, 200, 201, 202, 203, 300, 301, 302, 303, 304} {
		if actual[i].Version != want {
			t.Fatalf("caller changed the service migration plan at %d", i)
		}
	}
}

func TestServiceExposesNoRoutesEvenWithCredentialHeaders(t *testing.T) {
	svc, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/"}, {"GET", "/cp/v1/chains"}, {"POST", "/agent/v1/enroll"},
		{"GET", "/sub/test-marker"}, {"POST", "/login"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer test-marker")
			req.Header.Set("Cookie", "session=test-marker")
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound || rec.Header().Get("Set-Cookie") != "" || strings.Contains(rec.Body.String(), "test-marker") {
				t.Fatalf("status=%d headers=%v body=%q", rec.Code, rec.Header(), rec.Body.String())
			}
		})
	}
}
