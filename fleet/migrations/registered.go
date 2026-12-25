package migrations

import _ "embed"

//go:embed e02/0001_create_fleet_core.sql
var createFleetCoreSQL string

//go:embed e02/0002_create_operation_log.sql
var createOperationLogSQL string

// RegisteredPlan is the single E02 registration point for compiled migrations.
func RegisteredPlan() ([]Migration, error) {
	return Plan(Migration{
		Version: 1,
		Owner:   "E02",
		Package: "fleet/internal/control",
		Schema:  "fleet_core",
		SQL:     createFleetCoreSQL,
	}, Migration{
		Version: 2,
		Owner:   "E02",
		Package: "fleet/internal/control",
		Schema:  "fleet_core",
		SQL:     createOperationLogSQL,
	})
}
