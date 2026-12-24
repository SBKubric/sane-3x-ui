// Package control owns the fleet control-plane service boundary.
package control

import (
	"net/http"
	"slices"

	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
)

// Service is the offline control-plane scaffold, with no registered routes.
type Service struct {
	plan []migrations.Migration
}

// New checks the compiled registration plan without opening a socket or database.
func New() (*Service, error) {
	plan, err := migrations.RegisteredPlan()
	if err != nil {
		return nil, err
	}
	return &Service{plan: plan}, nil
}

// MigrationPlan returns an independent copy of the validated plan.
func (s *Service) MigrationPlan() []migrations.Migration {
	return slices.Clone(s.plan)
}

// ServeHTTP exposes nothing until the reviewed routes and security are wired.
func (*Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}
