package migrations

import _ "embed"

//go:embed e02/0001_create_fleet_core.sql
var createFleetCoreSQL string

//go:embed e02/0002_create_operation_log.sql
var createOperationLogSQL string

//go:embed e02/0003_neutral_enrollment.sql
var neutralEnrollmentSQL string

//go:embed e02/0004_subscription_catalog.sql
var subscriptionCatalogSQL string

//go:embed e02/0005_single_subscription.sql
var singleSubscriptionSQL string

//go:embed e07/0200_create_accounting.sql
var createAccountingSQL string

//go:embed e07/0201_usage.sql
var accountUsageSQL string

//go:embed e07/0202_unlimited_usage.sql
var unlimitedUsageSQL string

//go:embed e07/0203_reconcile.sql
var reconcileGrantSQL string

//go:embed e08/0300_published_projection.sql
var publishedProjectionSQL string

//go:embed e08/0301_published_usage.sql
var publishedUsageSQL string

//go:embed e08/0302_bearer_directory.sql
var bearerDirectorySQL string

//go:embed e08/0303_published_sealed.sql
var publishedSealedSQL string

//go:embed e08/0304_owner_checkpoint.sql
var ownerCheckpointSQL string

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
	}, Migration{
		Version: 3,
		Owner:   "E02",
		Package: "fleet/internal/control",
		Schema:  "fleet_core",
		SQL:     neutralEnrollmentSQL,
	}, Migration{
		Version: 4,
		Owner:   "E02",
		Package: "fleet/internal/control",
		Schema:  "fleet_core",
		SQL:     subscriptionCatalogSQL,
	}, Migration{
		Version: 5,
		Owner:   "E02",
		Package: "fleet/internal/control",
		Schema:  "fleet_core",
		SQL:     singleSubscriptionSQL,
	}, Migration{
		Version: 200,
		Owner:   "E07",
		Package: "fleet/internal/accounting",
		Schema:  "fleet_accounting",
		SQL:     createAccountingSQL,
	}, Migration{
		Version: 201,
		Owner:   "E07",
		Package: "fleet/internal/accounting",
		Schema:  "fleet_accounting",
		SQL:     accountUsageSQL,
	}, Migration{
		Version: 202,
		Owner:   "E07",
		Package: "fleet/internal/accounting",
		Schema:  "fleet_accounting",
		SQL:     unlimitedUsageSQL,
	}, Migration{
		Version: 203,
		Owner:   "E07",
		Package: "fleet/internal/accounting",
		Schema:  "fleet_accounting",
		SQL:     reconcileGrantSQL,
	}, Migration{
		Version: 300,
		Owner:   "E08",
		Package: "fleet/internal/feed",
		Schema:  "fleet_feed",
		SQL:     publishedProjectionSQL,
	}, Migration{
		Version: 301,
		Owner:   "E08",
		Package: "fleet/internal/feed",
		Schema:  "fleet_feed",
		SQL:     publishedUsageSQL,
	}, Migration{
		Version: 302,
		Owner:   "E08",
		Package: "fleet/internal/feed",
		Schema:  "fleet_feed",
		SQL:     bearerDirectorySQL,
	}, Migration{
		Version: 303,
		Owner:   "E08",
		Package: "fleet/internal/feed",
		Schema:  "fleet_feed",
		SQL:     publishedSealedSQL,
	}, Migration{
		Version: 304,
		Owner:   "E08",
		Package: "fleet/internal/feed",
		Schema:  "fleet_feed",
		SQL:     ownerCheckpointSQL,
	})
}
