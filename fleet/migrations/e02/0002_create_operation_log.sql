CREATE TABLE fleet_core.operation (
    id uuid PRIMARY KEY DEFAULT pg_catalog.gen_random_uuid(),
    owner_id uuid NOT NULL,
    target_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('EDGE_MOVE', 'EDGE_MOVE_ROLLBACK')),
    idempotency_key uuid NOT NULL,
    request_hash bytea NOT NULL CHECK (pg_catalog.octet_length(request_hash) = 32),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    phase text NOT NULL DEFAULT 'PLAN' CHECK (phase IN ('PLAN', 'RESERVED', 'STAGED',
        'SOURCE_REPLACED', 'SOURCE_STOPPED', 'SOURCE_FENCED', 'TARGET_APPLIED', 'TARGET_VERIFIED', 'COMMITTED')),
    status text NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'RUNNING', 'SUCCEEDED',
        'FAILED', 'PAUSED', 'QUARANTINED', 'CANCELLED')),
    CHECK ((phase = 'COMMITTED') = (status = 'SUCCEEDED')),
    UNIQUE (owner_id, target_id, kind, idempotency_key)
);

CREATE TABLE fleet_core.audit (
    operation_id uuid NOT NULL REFERENCES fleet_core.operation (id),
    revision bigint NOT NULL CHECK (revision > 0),
    actor_id uuid NOT NULL,
    phase text NOT NULL,
    status text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    PRIMARY KEY (operation_id, revision)
);

-- Outbox identity is stable across delivery retries. Its envelope is the corresponding
-- immutable audit revision, not the operation's mutable current state.
CREATE TABLE fleet_core.outbox (
    operation_id uuid NOT NULL,
    revision bigint NOT NULL,
    PRIMARY KEY (operation_id, revision),
    FOREIGN KEY (operation_id, revision) REFERENCES fleet_core.audit (operation_id, revision)
);

CREATE FUNCTION fleet_core.record_operation_event(p_id uuid, p_revision bigint, p_actor uuid, p_phase text, p_status text)
RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $event$
BEGIN
    INSERT INTO fleet_core.audit (operation_id, revision, actor_id, phase, status)
        VALUES (p_id, p_revision, p_actor, p_phase, p_status);
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation audit not recorded';
    END IF;
    INSERT INTO fleet_core.outbox (operation_id, revision) VALUES (p_id, p_revision);
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation outbox not recorded';
    END IF;
END;
$event$;

CREATE FUNCTION fleet_core.start_operation(p_owner uuid, p_target uuid, p_kind text, p_key uuid, p_hash bytea)
RETURNS TABLE (outcome text, operation_id uuid, revision bigint, phase text, status text)
LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, pg_temp AS $start$
DECLARE
    op fleet_core.operation%ROWTYPE;
BEGIN
    INSERT INTO fleet_core.operation (owner_id, target_id, kind, idempotency_key, request_hash)
        VALUES (p_owner, p_target, p_kind, p_key, p_hash)
        ON CONFLICT (owner_id, target_id, kind, idempotency_key) DO NOTHING
        RETURNING * INTO op;
    IF FOUND THEN
        PERFORM fleet_core.record_operation_event(op.id, op.revision, p_owner, op.phase, op.status);
        RETURN QUERY SELECT 'created'::text, op.id, op.revision, op.phase, op.status;
        RETURN;
    END IF;

    -- Keep this a separate query in a VOLATILE function: at READ COMMITTED a
    -- concurrent insert can win uniqueness checking after our insert snapshot.
    SELECT o.* INTO STRICT op FROM fleet_core.operation AS o
        WHERE o.owner_id = p_owner AND o.target_id = p_target AND o.kind = p_kind AND o.idempotency_key = p_key;
    IF op.request_hash IS DISTINCT FROM p_hash THEN
        RETURN QUERY SELECT 'conflict'::text, NULL::uuid, NULL::bigint, NULL::text, NULL::text;
    ELSE
        RETURN QUERY SELECT 'replayed'::text, op.id, op.revision, op.phase, op.status;
    END IF;
END;
$start$;

CREATE FUNCTION fleet_core.advance_operation(p_owner uuid, p_target uuid, p_kind text, p_id uuid, p_actor uuid,
    p_revision bigint, p_phase text, p_status text, p_next_phase text, p_next_status text)
RETURNS TABLE (outcome text, operation_id uuid, revision bigint, phase text, status text)
LANGUAGE plpgsql VOLATILE SET search_path = pg_catalog, pg_temp AS $advance$
DECLARE
    op fleet_core.operation%ROWTYPE;
BEGIN
    UPDATE fleet_core.operation AS o SET revision = o.revision + 1, phase = p_next_phase, status = p_next_status
        WHERE o.owner_id = p_owner AND o.target_id = p_target AND o.kind = p_kind AND o.id = p_id
            AND o.revision = p_revision AND o.phase = p_phase AND o.status = p_status
            AND (o.phase, o.status) IS DISTINCT FROM (p_next_phase, p_next_status)
        RETURNING o.* INTO op;
    IF NOT FOUND THEN
        RETURN QUERY SELECT 'stale'::text, NULL::uuid, NULL::bigint, NULL::text, NULL::text;
        RETURN;
    END IF;
    PERFORM fleet_core.record_operation_event(op.id, op.revision, p_actor, op.phase, op.status);
    RETURN QUERY SELECT 'advanced'::text, op.id, op.revision, op.phase, op.status;
END;
$advance$;

REVOKE EXECUTE ON FUNCTION fleet_core.record_operation_event(uuid, bigint, uuid, text, text),
    fleet_core.start_operation(uuid, uuid, text, uuid, bytea),
    fleet_core.advance_operation(uuid, uuid, text, uuid, uuid, bigint, text, text, text, text) FROM PUBLIC;
