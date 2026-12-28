-- PRIVATE E07 candidate; parent/E02 must register after 0201. Existing
-- bootstrap files stay immutable. NULL quota is unlimited accounting mode,
-- not a new entitlement or a limit. Keep a single bucket per subscription so
-- finite and unlimited seeding contend on the same unique key.
ALTER TABLE fleet_accounting.ledger ALTER COLUMN quota DROP NOT NULL;
ALTER TABLE fleet_accounting.ledger ADD CONSTRAINT ledger_unlimited_no_holds
    CHECK (quota IS NOT NULL OR (reserved = 0 AND quarantined = 0));
ALTER TABLE fleet_accounting.usage_event ALTER COLUMN grant_id DROP NOT NULL;

-- Only the fenced owner seeds a verified baseline; never switch mode or epoch.
CREATE FUNCTION fleet_accounting.open_unlimited_ledger(p_sub uuid, p_epoch bigint, p_spent bigint)
RETURNS text LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    bucket fleet_accounting.ledger%ROWTYPE;
    conflict_schema text;
    conflict_table text;
    conflict_constraint text;
BEGIN
    IF p_epoch < 0 OR p_spent < 0 THEN RETURN 'invalid'; END IF;
    -- The FK's (subscription_id, epoch) index may report a concurrent seed
    -- first. Handle only that additional constraint and read the winner below.
    BEGIN
        INSERT INTO fleet_accounting.ledger (subscription_id, epoch, quota, spent)
            VALUES (p_sub, p_epoch, NULL, p_spent) ON CONFLICT (subscription_id) DO NOTHING;
        IF FOUND THEN RETURN 'ok'; END IF;
    EXCEPTION WHEN unique_violation THEN
        GET STACKED DIAGNOSTICS conflict_schema = SCHEMA_NAME, conflict_table = TABLE_NAME,
            conflict_constraint = CONSTRAINT_NAME;
        IF (conflict_schema, conflict_table, conflict_constraint)
                IS DISTINCT FROM ('fleet_accounting', 'ledger', 'ledger_subscription_id_epoch_key') THEN
            RAISE;
        END IF;
    END;
    SELECT l.* INTO STRICT bucket FROM fleet_accounting.ledger l WHERE l.subscription_id = p_sub;
    IF bucket.epoch <> p_epoch THEN RETURN 'stale'; END IF;
    IF bucket.quota IS NOT NULL OR bucket.spent <> p_spent THEN RETURN 'conflict'; END IF;
    RETURN 'ok';
END;
$$;
REVOKE EXECUTE ON FUNCTION fleet_accounting.open_unlimited_ledger(uuid, bigint, bigint) FROM PUBLIC;

-- CREATE OR REPLACE preserves the existing routines' identities and ACLs.
CREATE OR REPLACE FUNCTION fleet_accounting.open_ledger(p_sub uuid, p_epoch bigint, p_quota bigint, p_spent bigint)
RETURNS text LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    bucket fleet_accounting.ledger%ROWTYPE;
    conflict_schema text;
    conflict_table text;
    conflict_constraint text;
BEGIN
    IF p_epoch < 0 OR p_quota < 0 OR p_spent < 0 OR p_spent > p_quota THEN
        RETURN 'conflict';
    END IF;
    -- As in open_unlimited_ledger, only the other seed key can also lose the race.
    BEGIN
        INSERT INTO fleet_accounting.ledger (subscription_id, epoch, quota, spent)
            VALUES (p_sub, p_epoch, p_quota, p_spent) ON CONFLICT (subscription_id) DO NOTHING;
        IF FOUND THEN RETURN 'ok'; END IF;
    EXCEPTION WHEN unique_violation THEN
        GET STACKED DIAGNOSTICS conflict_schema = SCHEMA_NAME, conflict_table = TABLE_NAME,
            conflict_constraint = CONSTRAINT_NAME;
        IF (conflict_schema, conflict_table, conflict_constraint)
                IS DISTINCT FROM ('fleet_accounting', 'ledger', 'ledger_subscription_id_epoch_key') THEN
            RAISE;
        END IF;
    END;
    SELECT l.* INTO STRICT bucket FROM fleet_accounting.ledger l WHERE l.subscription_id = p_sub;
    IF bucket.epoch <> p_epoch THEN RETURN 'stale'; END IF;
    IF (bucket.quota, bucket.spent) IS DISTINCT FROM (p_quota, p_spent) THEN RETURN 'conflict'; END IF;
    RETURN 'ok';
END;
$$;

CREATE OR REPLACE FUNCTION fleet_accounting.claim_bytes(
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
    -- NULL is the unlimited bucket, never a zero-cap or pending grant.
    IF bucket.quota IS NULL THEN
        RETURN QUERY SELECT 'conflict', NULL::uuid, NULL::bigint, NULL::bigint, NULL::bigint;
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

CREATE OR REPLACE FUNCTION fleet_accounting.apply_usage(
    p_chain uuid, p_node uuid, p_assignment uuid, p_generation bigint, p_incarnation uuid,
    p_first_seq bigint, p_events jsonb
) RETURNS TABLE (outcome text, ack_seq bigint)
LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    cursor_row fleet_accounting.usage_cursor%ROWTYPE;
    bucket fleet_accounting.ledger%ROWTYPE;
    all_buckets_locked boolean;
    grant_row fleet_accounting.byte_grant%ROWTYPE;
    item record;
    local_bytes bytea;
    quantity bigint;
    current_ack bigint;
    batch_size integer;
BEGIN
    IF p_generation < 0 OR p_first_seq <= 0 OR jsonb_typeof(p_events) <> 'array' THEN
        RAISE SQLSTATE 'F0701' USING MESSAGE = 'invalid';
    END IF;
    batch_size := jsonb_array_length(p_events);
    IF batch_size = 0 THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'invalid'; END IF;
    IF p_first_seq > 9223372036854775807 - (batch_size - 1) THEN
        RAISE SQLSTATE 'F0701' USING MESSAGE = 'range';
    END IF;

    -- At READ COMMITTED this volatile routine observes the row committed by
    -- a competing INSERT before taking the stream lock. Never rebind a key.
    INSERT INTO fleet_accounting.usage_cursor (chain_id, agent_incarnation, node_id, assignment_id, assignment_generation)
        VALUES (p_chain, p_incarnation, p_node, p_assignment, p_generation)
        ON CONFLICT (chain_id, agent_incarnation) DO NOTHING;
    SELECT c.* INTO STRICT cursor_row FROM fleet_accounting.usage_cursor c
        WHERE c.chain_id = p_chain AND c.agent_incarnation = p_incarnation FOR UPDATE;
    IF cursor_row.node_id <> p_node THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'scope'; END IF;
    IF (cursor_row.assignment_id, cursor_row.assignment_generation) <> (p_assignment, p_generation) THEN
        RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale';
    END IF;
    current_ack := cursor_row.ack_seq;

    -- A stream can span subscriptions. Lock every relevant ledger in UUID
    -- order, regardless of report order. Claim and quarantine lock the same
    -- ledger rows, and neither takes a stream lock. Keep grant access below.
    -- Refuse a missing bucket at this cut: a concurrent seed appearing at a
    -- later statement must not bypass the ordered locks.
    WITH targets AS MATERIALIZED (
        SELECT DISTINCT (e.value->>'subscription_id')::uuid AS id FROM jsonb_array_elements(p_events) e
    ), locked AS MATERIALIZED (
        SELECT l.subscription_id FROM fleet_accounting.ledger l JOIN targets t ON l.subscription_id = t.id
        ORDER BY l.subscription_id FOR UPDATE OF l
    ) SELECT (SELECT count(*) FROM locked) = (SELECT count(*) FROM targets) INTO all_buckets_locked;
    IF NOT all_buckets_locked THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale'; END IF;

    FOR item IN
        SELECT e.*, a.pos FROM jsonb_array_elements(p_events) WITH ORDINALITY AS a(value, pos)
        CROSS JOIN LATERAL jsonb_to_record(a.value) AS e(seq bigint, subscription_id uuid, local_id text, epoch bigint,
            grant_id uuid, up_bytes bigint, down_bytes bigint, observed_at_ns bigint)
        ORDER BY a.pos
    LOOP
        local_bytes := decode(item.local_id, 'base64');
        IF item.seq IS NULL OR item.seq <= 0 OR item.subscription_id IS NULL
            OR local_bytes IS NULL OR octet_length(local_bytes) = 0 OR item.epoch IS NULL OR item.epoch < 0
            OR item.up_bytes IS NULL OR item.up_bytes < 0 OR item.down_bytes IS NULL OR item.down_bytes < 0
            OR item.observed_at_ns IS NULL OR item.observed_at_ns < 0 THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'invalid';
        END IF;
        IF item.up_bytes > 9223372036854775807 - item.down_bytes THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'range';
        END IF;
        IF item.seq <> p_first_seq + (item.pos - 1) THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;
        quantity := item.up_bytes + item.down_bytes;

        SELECT l.* INTO STRICT bucket FROM fleet_accounting.ledger l WHERE l.subscription_id = item.subscription_id;
        IF (bucket.quota IS NULL) <> (item.grant_id IS NULL) THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;

        IF item.grant_id IS NOT NULL THEN
            -- Scope precedes any replay lookup. The subscription and issuer
            -- must be the grant's own, even if the request has an authorized ID
            -- for another grant or reports a delta of zero.
            SELECT g.* INTO grant_row FROM fleet_accounting.byte_grant g WHERE g.id = item.grant_id;
            IF NOT FOUND OR (grant_row.subscription_id, grant_row.chain_id, grant_row.node_id)
                    <> (item.subscription_id, p_chain, p_node) THEN
                RAISE SQLSTATE 'F0701' USING MESSAGE = 'scope';
            END IF;
            IF (grant_row.assignment_id, grant_row.assignment_generation, grant_row.agent_incarnation, grant_row.epoch)
                    <> (p_assignment, p_generation, p_incarnation, item.epoch) THEN
                RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale';
            END IF;
            IF item.observed_at_ns < grant_row.not_before_ns OR item.observed_at_ns >= grant_row.not_after_ns THEN
                RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
            END IF;
        END IF;
        IF bucket.epoch <> item.epoch THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale'; END IF;

        IF item.seq <= current_ack THEN
            PERFORM 1 FROM fleet_accounting.usage_event u
                WHERE (u.chain_id, u.agent_incarnation, u.seq) = (p_chain, p_incarnation, item.seq)
                AND (u.subscription_id, u.local_id, u.epoch, u.grant_id, u.up_bytes, u.down_bytes, u.observed_at_ns)
                    IS NOT DISTINCT FROM
                    (item.subscription_id, local_bytes, item.epoch, item.grant_id, item.up_bytes, item.down_bytes, item.observed_at_ns);
            IF NOT FOUND THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict'; END IF;
            CONTINUE;
        END IF;
        IF item.seq - current_ack <> 1 THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict'; END IF;
        IF item.grant_id IS NOT NULL AND quantity > grant_row.amount - grant_row.used THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;

        IF quantity > 0 AND bucket.quota IS NULL THEN
            IF bucket.spent > 9223372036854775807 - quantity THEN
                RAISE SQLSTATE 'F0701' USING MESSAGE = 'range';
            END IF;
            UPDATE fleet_accounting.ledger l SET spent = l.spent + quantity
                WHERE l.subscription_id = item.subscription_id AND l.epoch = item.epoch AND l.quota IS NULL;
            IF NOT FOUND THEN RAISE EXCEPTION 'unlimited usage ledger write missing'; END IF;
        ELSIF quantity > 0 THEN
            UPDATE fleet_accounting.byte_grant g SET used = g.used + quantity WHERE g.id = grant_row.id;
            IF NOT FOUND THEN RAISE EXCEPTION 'usage grant write missing'; END IF;
            UPDATE fleet_accounting.ledger l SET spent = l.spent + quantity,
                reserved = l.reserved - CASE WHEN grant_row.quarantined THEN 0 ELSE quantity END,
                quarantined = l.quarantined - CASE WHEN grant_row.quarantined THEN quantity ELSE 0 END
                WHERE l.subscription_id = item.subscription_id AND l.epoch = item.epoch;
            IF NOT FOUND THEN RAISE EXCEPTION 'usage ledger write missing'; END IF;
        END IF;
        INSERT INTO fleet_accounting.usage_event
            (chain_id, agent_incarnation, seq, subscription_id, local_id, epoch, grant_id, up_bytes, down_bytes, observed_at_ns)
            VALUES (p_chain, p_incarnation, item.seq, item.subscription_id, local_bytes, item.epoch,
                item.grant_id, item.up_bytes, item.down_bytes, item.observed_at_ns);
        IF NOT FOUND THEN RAISE EXCEPTION 'usage event write missing'; END IF;
        current_ack := item.seq;
    END LOOP;

    IF current_ack <> cursor_row.ack_seq THEN
        UPDATE fleet_accounting.usage_cursor c SET ack_seq = current_ack
            WHERE c.chain_id = p_chain AND c.agent_incarnation = p_incarnation;
        IF NOT FOUND THEN RAISE EXCEPTION 'usage cursor write missing'; END IF;
    END IF;
    RETURN QUERY SELECT 'ok', current_ack;
EXCEPTION WHEN SQLSTATE 'F0701' THEN
    -- A refused batch must unwind even the provisional stream and any
    -- earlier writes in its suffix. Unexpected SQL errors escape to the
    -- adapter as a redacted UNAVAILABLE, not a successful commit or ACK.
    IF SQLERRM NOT IN ('invalid', 'range', 'scope', 'stale', 'conflict') THEN RAISE; END IF;
    RETURN QUERY SELECT SQLERRM, NULL::bigint;
END;
$$;
