CREATE SCHEMA fleet_accounting;

-- Fixed, owner-seeded finite epoch. No policy, entitlement or issuer registry.
CREATE TABLE fleet_accounting.ledger (
    subscription_id uuid PRIMARY KEY,
    epoch bigint NOT NULL CHECK (epoch >= 0),
    quota bigint NOT NULL CHECK (quota >= 0),
    spent bigint NOT NULL CHECK (spent >= 0),
    reserved bigint NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    quarantined bigint NOT NULL DEFAULT 0 CHECK (quarantined >= 0),
    UNIQUE (subscription_id, epoch),
    CHECK (spent::numeric + reserved + quarantined <= quota)
);

CREATE TABLE fleet_accounting.byte_grant (
    chain_id uuid NOT NULL,
    node_id uuid NOT NULL,
    assignment_id uuid NOT NULL,
    assignment_generation bigint NOT NULL CHECK (assignment_generation >= 0),
    agent_incarnation uuid NOT NULL,
    idempotency_key uuid NOT NULL,
    subscription_id uuid NOT NULL,
    epoch bigint NOT NULL,
    desired bigint NOT NULL CHECK (desired > 0),
    id uuid UNIQUE,
    amount bigint,
    not_before_ns bigint,
    not_after_ns bigint,
    quarantined boolean NOT NULL DEFAULT false,
    PRIMARY KEY (chain_id, node_id, assignment_id, assignment_generation, agent_incarnation, idempotency_key),
    FOREIGN KEY (subscription_id, epoch) REFERENCES fleet_accounting.ledger (subscription_id, epoch),
    -- NULL receipt columns represent an immutable RESERVED_PENDING result.
    CHECK ((id IS NULL AND amount IS NULL AND not_before_ns IS NULL AND not_after_ns IS NULL AND NOT quarantined)
        OR (id IS NOT NULL AND amount IS NOT NULL AND amount BETWEEN 1 AND LEAST(desired, 268435456)
            AND not_before_ns IS NOT NULL AND not_after_ns IS NOT NULL AND not_before_ns >= 0
            AND not_after_ns > not_before_ns AND not_after_ns - not_before_ns <= 3600000000000))
);

CREATE INDEX byte_grant_active_expiry ON fleet_accounting.byte_grant (subscription_id, epoch, not_after_ns)
    WHERE id IS NOT NULL AND NOT quarantined;

CREATE FUNCTION fleet_accounting.open_ledger(p_sub uuid, p_epoch bigint, p_quota bigint, p_spent bigint)
RETURNS text LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    bucket fleet_accounting.ledger%ROWTYPE;
BEGIN
    IF p_epoch < 0 OR p_quota < 0 OR p_spent < 0 OR p_spent > p_quota THEN
        RETURN 'conflict';
    END IF;
    INSERT INTO fleet_accounting.ledger (subscription_id, epoch, quota, spent)
        VALUES (p_sub, p_epoch, p_quota, p_spent) ON CONFLICT (subscription_id) DO NOTHING;
    IF FOUND THEN RETURN 'ok'; END IF;
    SELECT l.* INTO STRICT bucket FROM fleet_accounting.ledger l WHERE l.subscription_id = p_sub;
    IF bucket.epoch <> p_epoch THEN RETURN 'stale'; END IF;
    IF (bucket.quota, bucket.spent) <> (p_quota, p_spent) THEN RETURN 'conflict'; END IF;
    RETURN 'ok';
END;
$$;

CREATE FUNCTION fleet_accounting.claim_bytes(
    p_sub uuid, p_chain uuid, p_node uuid, p_assignment uuid, p_generation bigint, p_incarnation uuid,
    p_key uuid, p_epoch bigint, p_desired bigint, p_current_epoch bigint, p_current_quota bigint,
    p_allow boolean, p_expires_ns bigint, p_now_ns bigint
) RETURNS TABLE (outcome text, grant_id uuid, granted bigint, start_ns bigint, end_ns bigint)
LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    bucket fleet_accounting.ledger%ROWTYPE;
    prior fleet_accounting.byte_grant%ROWTYPE;
    available bigint;
    window_end numeric;
BEGIN
    IF p_generation < 0 OR p_epoch < 0 OR p_current_epoch < 0 OR p_desired <= 0
        OR p_now_ns < 0 OR p_expires_ns < -1 OR p_current_quota < -1 THEN
        RETURN QUERY SELECT 'invalid', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;

    -- One writer per subscription. All read-modify-write work follows this
    -- lock. The volatile routine observes committed writes at READ COMMITTED.
    SELECT l.* INTO bucket FROM fleet_accounting.ledger l WHERE l.subscription_id = p_sub FOR UPDATE;
    SELECT g.* INTO prior FROM fleet_accounting.byte_grant g
      WHERE (g.chain_id, g.node_id, g.assignment_id, g.assignment_generation, g.agent_incarnation, g.idempotency_key)
          = (p_chain, p_node, p_assignment, p_generation, p_incarnation, p_key);
    IF FOUND THEN
        IF (prior.subscription_id, prior.epoch, prior.desired) = (p_sub, p_epoch, p_desired) THEN
            -- The issuer and key are already matched by the lookup; the above
            -- tuple is the rest of the validated, fixed CE-v1 claim request.
            RETURN QUERY SELECT 'ok', prior.id, prior.amount, prior.not_before_ns, prior.not_after_ns;
        ELSE
            RETURN QUERY SELECT 'idempotency', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
        END IF;
        RETURN;
    END IF;
    IF bucket.subscription_id IS NULL OR p_epoch <> p_current_epoch OR bucket.epoch <> p_epoch THEN
        RETURN QUERY SELECT 'stale', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;
    available := bucket.quota - bucket.spent - bucket.reserved - bucket.quarantined;
    IF NOT p_allow OR p_current_quota <> bucket.quota OR p_expires_ns BETWEEN 0 AND p_now_ns
        OR (available = 0 AND bucket.reserved = 0 AND bucket.quarantined = 0) THEN
        RETURN QUERY SELECT 'conflict', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;

    IF available > 0 THEN
        -- CE initial lab window and cap; not wire bounds or grounds for release.
        window_end := LEAST(p_now_ns::numeric + 3600000000000, NULLIF(p_expires_ns, -1));
        IF window_end > 9223372036854775807 THEN
            RETURN QUERY SELECT 'range', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
            RETURN;
        END IF;
        prior.id := pg_catalog.gen_random_uuid();
        prior.amount := LEAST(p_desired, available, 268435456);
        prior.not_before_ns := p_now_ns;
        prior.not_after_ns := window_end::bigint;
    END IF;
    INSERT INTO fleet_accounting.byte_grant (chain_id, node_id, assignment_id, assignment_generation, agent_incarnation,
        idempotency_key, subscription_id, epoch, desired, id, amount, not_before_ns, not_after_ns)
        VALUES (p_chain, p_node, p_assignment, p_generation, p_incarnation, p_key, p_sub, p_epoch, p_desired,
            prior.id, prior.amount, prior.not_before_ns, prior.not_after_ns)
        ON CONFLICT (chain_id, node_id, assignment_id, assignment_generation, agent_incarnation, idempotency_key) DO NOTHING;
    IF NOT FOUND THEN
        -- A competing authorized target can use the same issuer key despite
        -- locking a different ledger. Neither its receipt nor any debit is returned here.
        PERFORM 1 FROM fleet_accounting.byte_grant g
          WHERE (g.chain_id, g.node_id, g.assignment_id, g.assignment_generation, g.agent_incarnation, g.idempotency_key)
              = (p_chain, p_node, p_assignment, p_generation, p_incarnation, p_key);
        IF NOT FOUND THEN RAISE EXCEPTION 'claim result write missing'; END IF;
        RETURN QUERY SELECT 'idempotency', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
        RETURN;
    END IF;
    IF prior.amount IS NOT NULL THEN
        UPDATE fleet_accounting.ledger l SET reserved = l.reserved + prior.amount WHERE l.subscription_id = p_sub;
        IF NOT FOUND THEN RAISE EXCEPTION 'reservation write missing'; END IF;
    END IF;
    RETURN QUERY SELECT 'ok', prior.id, prior.amount, prior.not_before_ns, prior.not_after_ns;
END;
$$;

CREATE FUNCTION fleet_accounting.quarantine_expired(p_sub uuid, p_epoch bigint, p_now_ns bigint)
RETURNS text LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    moved bigint;
BEGIN
    IF p_epoch < 0 OR p_now_ns < 0 THEN RETURN 'invalid'; END IF;
    PERFORM 1 FROM fleet_accounting.ledger l WHERE l.subscription_id = p_sub AND l.epoch = p_epoch FOR UPDATE;
    IF NOT FOUND THEN RETURN 'stale'; END IF;
    WITH expired AS (
        UPDATE fleet_accounting.byte_grant g SET quarantined = true
        WHERE g.subscription_id = p_sub AND g.epoch = p_epoch AND g.id IS NOT NULL AND NOT g.quarantined
            AND g.not_after_ns <= p_now_ns
        RETURNING g.amount
    ) SELECT COALESCE(sum(amount), 0)::bigint INTO moved FROM expired;
    IF moved > 0 THEN
        UPDATE fleet_accounting.ledger l SET reserved = l.reserved - moved, quarantined = l.quarantined + moved
        WHERE l.subscription_id = p_sub AND l.epoch = p_epoch;
        IF NOT FOUND THEN RAISE EXCEPTION 'quarantine write missing'; END IF;
    END IF;
    RETURN 'ok';
END;
$$;

REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA fleet_accounting FROM PUBLIC;
