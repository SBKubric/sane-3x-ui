-- 0200 claims (including pending receipts) remain immutable. Only the
-- unspent part of each actual tranche belongs to either held ledger bucket.
ALTER TABLE fleet_accounting.byte_grant
    ADD COLUMN used bigint NOT NULL DEFAULT 0 CHECK (used >= 0 AND used <= COALESCE(amount, 0));

CREATE TABLE fleet_accounting.usage_cursor (
    chain_id uuid NOT NULL,
    agent_incarnation uuid NOT NULL,
    node_id uuid NOT NULL,
    assignment_id uuid NOT NULL,
    assignment_generation bigint NOT NULL CHECK (assignment_generation >= 0),
    ack_seq bigint NOT NULL DEFAULT 0 CHECK (ack_seq >= 0),
    PRIMARY KEY (chain_id, agent_incarnation)
);

CREATE TABLE fleet_accounting.usage_event (
    chain_id uuid NOT NULL,
    agent_incarnation uuid NOT NULL,
    seq bigint NOT NULL CHECK (seq > 0),
    subscription_id uuid NOT NULL,
    local_id bytea NOT NULL CHECK (octet_length(local_id) > 0),
    epoch bigint NOT NULL,
    grant_id uuid NOT NULL REFERENCES fleet_accounting.byte_grant (id),
    up_bytes bigint NOT NULL CHECK (up_bytes >= 0),
    down_bytes bigint NOT NULL CHECK (down_bytes >= 0),
    observed_at_ns bigint NOT NULL CHECK (observed_at_ns >= 0),
    PRIMARY KEY (chain_id, agent_incarnation, seq),
    FOREIGN KEY (chain_id, agent_incarnation) REFERENCES fleet_accounting.usage_cursor (chain_id, agent_incarnation),
    FOREIGN KEY (subscription_id, epoch) REFERENCES fleet_accounting.ledger (subscription_id, epoch),
    CHECK (up_bytes::numeric + down_bytes <= 9223372036854775807)
);

-- Internal, already authorized owner call. E02/E05 (not E07 tables) must
-- resolve and fence the current REAL and local bindings before calling.
CREATE FUNCTION fleet_accounting.apply_usage(
    p_chain uuid, p_node uuid, p_assignment uuid, p_generation bigint, p_incarnation uuid,
    p_first_seq bigint, p_events jsonb
) RETURNS TABLE (outcome text, ack_seq bigint)
LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    cursor_row fleet_accounting.usage_cursor%ROWTYPE;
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
    PERFORM l.subscription_id FROM fleet_accounting.ledger l
        WHERE l.subscription_id IN (SELECT (e.value->>'subscription_id')::uuid FROM jsonb_array_elements(p_events) e)
        ORDER BY l.subscription_id FOR UPDATE;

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
        IF item.seq <> p_first_seq + (item.pos - 1) OR item.grant_id IS NULL THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;
        quantity := item.up_bytes + item.down_bytes;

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

        IF item.seq <= current_ack THEN
            PERFORM 1 FROM fleet_accounting.usage_event u
                WHERE (u.chain_id, u.agent_incarnation, u.seq) = (p_chain, p_incarnation, item.seq)
                AND (u.subscription_id, u.local_id, u.epoch, u.grant_id, u.up_bytes, u.down_bytes, u.observed_at_ns)
                    = (item.subscription_id, local_bytes, item.epoch, item.grant_id, item.up_bytes, item.down_bytes, item.observed_at_ns);
            IF NOT FOUND THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict'; END IF;
            CONTINUE;
        END IF;
        IF item.seq - current_ack <> 1 OR quantity > grant_row.amount - grant_row.used THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;

        IF quantity > 0 THEN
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

REVOKE EXECUTE ON FUNCTION fleet_accounting.apply_usage(uuid, uuid, uuid, bigint, uuid, bigint, jsonb) FROM PUBLIC;

-- Preserve 0200's signature, invoker, strictness, SQL path and existing ACL
-- (CREATE OR REPLACE). Still move held capacity, never release it on expiry.
CREATE OR REPLACE FUNCTION fleet_accounting.quarantine_expired(p_sub uuid, p_epoch bigint, p_now_ns bigint)
RETURNS text LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    expected bigint;
    written bigint;
    moved bigint;
BEGIN
    IF p_epoch < 0 OR p_now_ns < 0 THEN RETURN 'invalid'; END IF;
    PERFORM 1 FROM fleet_accounting.ledger l WHERE l.subscription_id = p_sub AND l.epoch = p_epoch FOR UPDATE;
    IF NOT FOUND THEN RETURN 'stale'; END IF;
    WITH candidates AS MATERIALIZED (
        SELECT g.id FROM fleet_accounting.byte_grant g
        WHERE g.subscription_id = p_sub AND g.epoch = p_epoch AND g.id IS NOT NULL AND NOT g.quarantined
            AND g.not_after_ns <= p_now_ns
    ), expired AS (
        UPDATE fleet_accounting.byte_grant g SET quarantined = true
        FROM candidates c WHERE g.id = c.id
        RETURNING g.amount - g.used AS remaining
    ) SELECT (SELECT count(*) FROM candidates), count(*), COALESCE(sum(remaining), 0)::bigint
      INTO expected, written, moved FROM expired;
    IF written <> expected THEN RAISE EXCEPTION 'quarantine grant write missing'; END IF;
    IF moved > 0 THEN
        UPDATE fleet_accounting.ledger l SET reserved = l.reserved - moved, quarantined = l.quarantined + moved
        WHERE l.subscription_id = p_sub AND l.epoch = p_epoch;
        IF NOT FOUND THEN RAISE EXCEPTION 'quarantine write missing'; END IF;
    END IF;
    RETURN 'ok';
END;
$$;
