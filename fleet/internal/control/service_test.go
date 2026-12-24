package control

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServiceLoadsOnlyCoreSchemaBootstrap(t *testing.T) {
	svc, err := New()
	if err != nil {
		t.Fatal(err)
	}
	plan := svc.MigrationPlan()
	if len(plan) != 1 {
		t.Fatalf("got %d registrations; want the single schema bootstrap", len(plan))
	}
	m := plan[0]
	if m.Version != 1 || m.Owner != "E02" || m.Package != "fleet/internal/control" || m.Schema != "fleet_core" || strings.TrimSpace(m.SQL) != "CREATE SCHEMA fleet_core;" {
		t.Fatalf("unexpected bootstrap: %+v", m)
	}
	plan[0].Version = 2
	if actual := svc.MigrationPlan()[0].Version; actual != 1 {
		t.Fatalf("callers changed the service migration plan to version %d", actual)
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
