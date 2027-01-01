CREATE TABLE fleet_core.account (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL,
    display_name text NOT NULL CHECK (display_name <> ''),
    state text NOT NULL CHECK (state IN ('ACTIVE', 'RETIRED')),
    revision bigint NOT NULL CHECK (revision > 0),
    UNIQUE (owner_id, id)
);

CREATE TABLE fleet_core.subscription (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL,
    account_id uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    epoch bigint NOT NULL CHECK (epoch >= 0),
    quota_bytes bigint CHECK (quota_bytes >= 0),
    expires_at_ns numeric CHECK (pg_catalog.scale(expires_at_ns) = 0
        AND expires_at_ns BETWEEN 0 AND 253402300799999999999),
    enabled boolean NOT NULL,
    revoked boolean NOT NULL,
    UNIQUE (owner_id, id),
    FOREIGN KEY (owner_id, account_id) REFERENCES fleet_core.account (owner_id, id),
    CHECK (id <> account_id)
);

REVOKE ALL ON TABLE fleet_core.account, fleet_core.subscription FROM PUBLIC;

ALTER TABLE fleet_core.operation ADD COLUMN result_subscription_id uuid;

ALTER TABLE fleet_core.operation
    ADD CONSTRAINT operation_result_subscription_fkey
        FOREIGN KEY (owner_id, result_subscription_id) REFERENCES fleet_core.subscription (owner_id, id)
        DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT operation_result_subscription_id_key UNIQUE (result_subscription_id);

ALTER TABLE fleet_core.operation DROP CONSTRAINT operation_kind_check;

ALTER TABLE fleet_core.operation ADD CONSTRAINT operation_kind_check CHECK (
    (kind IN ('EDGE_MOVE', 'EDGE_MOVE_ROLLBACK') AND result_subscription_id IS NULL)
    OR (kind = 'SUBSCRIPTION_CREATE' AND result_subscription_id IS NOT NULL
        AND revision = 1 AND phase = 'COMMITTED' AND status = 'SUCCEEDED'));

CREATE FUNCTION fleet_core.guard_catalog_operation()
RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $guard$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.kind = 'SUBSCRIPTION_CREATE' THEN
            RAISE EXCEPTION 'immutable subscription create operation';
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.kind = 'SUBSCRIPTION_CREATE' OR NEW.kind = 'SUBSCRIPTION_CREATE' THEN
        RAISE EXCEPTION 'immutable subscription create operation';
    END IF;
    RETURN NEW;
END;
$guard$;

REVOKE EXECUTE ON FUNCTION fleet_core.guard_catalog_operation() FROM PUBLIC;

CREATE TRIGGER operation_catalog_immutable BEFORE UPDATE OR DELETE ON fleet_core.operation
    FOR EACH ROW EXECUTE FUNCTION fleet_core.guard_catalog_operation();
