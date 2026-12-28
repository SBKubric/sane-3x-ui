-- E02 stores non-secret invitation metadata only. Rows may precede registration,
-- and several different invitations may target one node. Keep consumed/revoked
-- rows so an owner-issued ID cannot be seeded again.
CREATE TABLE fleet_core.agent (
    id text PRIMARY KEY CHECK (id <> ''),
    node_id uuid NOT NULL CHECK (node_id::text ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    expires_at timestamptz NOT NULL CHECK (pg_catalog.isfinite(expires_at)),
    expiry_submicro_nanos smallint NOT NULL CHECK (expiry_submicro_nanos BETWEEN 0 AND 999),
    consumed boolean NOT NULL DEFAULT false,
    revoked boolean NOT NULL DEFAULT false
);

-- There is at most one neutral binding per stable node. The original verified
-- identity remains separate from the current binding; no chain or assignment.
CREATE TABLE fleet_core.node (
    id uuid PRIMARY KEY CHECK (id::text ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    status text NOT NULL CHECK (status IN ('PENDING_APPROVAL', 'UNASSIGNED')),
    revision numeric NOT NULL CHECK (pg_catalog.scale(revision) = 0 AND revision BETWEEN 1 AND 18446744073709551615),
    active boolean NOT NULL,
    enrolled_fingerprint text NOT NULL CHECK (enrolled_fingerprint <> ''),
    enrolled_incarnation uuid NOT NULL CHECK (enrolled_incarnation::text ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    enrolled_generation text NOT NULL CHECK (enrolled_generation ~ '^(0|[1-9][0-9]*)$'),
    current_fingerprint text NOT NULL CHECK (current_fingerprint <> ''),
    current_incarnation uuid NOT NULL CHECK (current_incarnation::text ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    current_generation text NOT NULL CHECK (current_generation ~ '^(0|[1-9][0-9]*)$')
);
