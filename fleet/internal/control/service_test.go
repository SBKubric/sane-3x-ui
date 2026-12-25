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
	if len(plan) != 2 {
		t.Fatalf("got %d registrations; want bootstrap and operation log", len(plan))
	}
	for i, m := range plan {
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
	plan[0].Version, plan[1].Version = 0, 0
	if actual := svc.MigrationPlan(); actual[0].Version != 1 || actual[1].Version != 2 {
		t.Fatal("caller changed the service migration plan")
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
