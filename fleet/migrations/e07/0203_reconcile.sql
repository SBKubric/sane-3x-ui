-- Only the fenced owner may call reconciliation. It has already verified
-- historical retirement, blocked reactivation, and verified each terminal cut.
-- These columns record that evidence; they do not establish retirement.
ALTER TABLE fleet_accounting.byte_grant
    ADD COLUMN stop_ref text,
    ADD COLUMN checkpoint_ref text,
    ADD COLUMN final_cursor bigint,
    ADD COLUMN closed boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT byte_grant_reconciliation_shape CHECK (
        (stop_ref IS NULL OR pg_catalog.octet_length(stop_ref) > 0)
        AND ((checkpoint_ref IS NULL AND final_cursor IS NULL)
            OR (checkpoint_ref IS NOT NULL AND pg_catalog.octet_length(checkpoint_ref) > 0
                AND final_cursor IS NOT NULL AND final_cursor >= 0 AND (final_cursor > 0 OR used = 0)))
        AND ((stop_ref IS NULL AND checkpoint_ref IS NULL) OR (id IS NOT NULL AND quarantined))
        AND (stop_ref IS NULL OR checkpoint_ref IS NULL OR stop_ref COLLATE pg_catalog."C" = checkpoint_ref)
        AND (NOT closed OR (stop_ref IS NOT NULL AND checkpoint_ref IS NOT NULL))
    );

CREATE FUNCTION fleet_accounting.reconcile_grant(
    p_op text, p_sub uuid, p_grant uuid, p_epoch bigint, p_chain uuid, p_node uuid,
    p_assignment uuid, p_generation bigint, p_incarnation uuid, p_ref text,
    p_final_cursor bigint, p_final_consumed bigint
) RETURNS text
LANGUAGE plpgsql STRICT SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    op text COLLATE pg_catalog."C" := p_op;
    cursor_row fleet_accounting.usage_cursor%ROWTYPE;
    bucket fleet_accounting.ledger%ROWTYPE;
    grant_row fleet_accounting.byte_grant%ROWTYPE;
    remaining bigint;
    moved bigint := 0;
    debit bigint := 0;
    released bigint := 0;
BEGIN
    IF op NOT IN ('stop', 'checkpoint', 'reconcile') OR p_epoch < 0 OR p_generation < 0
        OR p_final_cursor < 0 OR p_final_consumed < 0
        OR ((op = 'reconcile') <> (pg_catalog.octet_length(p_ref) = 0))
        OR (op <> 'checkpoint' AND (p_final_cursor <> 0 OR p_final_consumed <> 0)) THEN
        RETURN 'invalid';
    END IF;

    -- Identify immutable ownership without locking before any fence check or
    -- speculative stream insert. A foreign grant never enters the lock chain.
    SELECT g.* INTO grant_row FROM fleet_accounting.byte_grant g
        WHERE (g.id, g.subscription_id, g.chain_id, g.node_id) = (p_grant, p_sub, p_chain, p_node);
    IF NOT FOUND THEN RETURN 'scope'; END IF;
    -- An incorrect incarnation might already name another node's stream.
    -- Classify the request against the owned grant before consulting that stream.
    IF (grant_row.assignment_id, grant_row.assignment_generation, grant_row.agent_incarnation, grant_row.epoch)
            <> (p_assignment, p_generation, p_incarnation, p_epoch) THEN
        RETURN 'stale';
    END IF;

    -- Follow apply_usage's lock order. Re-read all authoritative fields under
    -- those locks at READ COMMITTED, including on an otherwise exact replay.
    SELECT c.* INTO cursor_row FROM fleet_accounting.usage_cursor c
        WHERE (c.chain_id, c.agent_incarnation) = (p_chain, p_incarnation) FOR UPDATE;
    IF NOT FOUND THEN
        INSERT INTO fleet_accounting.usage_cursor (chain_id, agent_incarnation, node_id, assignment_id, assignment_generation)
            VALUES (p_chain, p_incarnation, p_node, p_assignment, p_generation)
            ON CONFLICT (chain_id, agent_incarnation) DO NOTHING;
        SELECT c.* INTO STRICT cursor_row FROM fleet_accounting.usage_cursor c
            WHERE (c.chain_id, c.agent_incarnation) = (p_chain, p_incarnation) FOR UPDATE;
    END IF;
    IF cursor_row.node_id <> p_node THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'scope'; END IF;
    IF (cursor_row.assignment_id, cursor_row.assignment_generation) <> (p_assignment, p_generation) THEN
        RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale';
    END IF;

    SELECT l.* INTO bucket FROM fleet_accounting.ledger l
        WHERE (l.subscription_id, l.epoch) = (p_sub, p_epoch) FOR UPDATE;
    IF NOT FOUND THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale'; END IF;
    SELECT g.* INTO grant_row FROM fleet_accounting.byte_grant g
        WHERE (g.id, g.subscription_id, g.chain_id, g.node_id) = (p_grant, p_sub, p_chain, p_node) FOR UPDATE;
    IF NOT FOUND THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'scope'; END IF;
    IF (grant_row.assignment_id, grant_row.assignment_generation, grant_row.agent_incarnation, grant_row.epoch)
            <> (p_assignment, p_generation, p_incarnation, p_epoch) THEN
        RAISE SQLSTATE 'F0701' USING MESSAGE = 'stale';
    END IF;
    IF bucket.quota IS NULL THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict'; END IF;

    remaining := grant_row.amount - grant_row.used;
    IF op = 'reconcile' THEN
        IF grant_row.stop_ref IS NULL OR grant_row.checkpoint_ref IS NULL
            OR grant_row.stop_ref COLLATE pg_catalog."C" <> grant_row.checkpoint_ref THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;
        IF grant_row.closed THEN RETURN 'ok'; END IF;
        grant_row.closed := true;
        released := remaining;
    ELSE
        IF (grant_row.stop_ref IS NOT NULL AND grant_row.stop_ref COLLATE pg_catalog."C" <> p_ref)
            OR (grant_row.checkpoint_ref IS NOT NULL AND grant_row.checkpoint_ref COLLATE pg_catalog."C" <> p_ref) THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
        END IF;
        IF op = 'stop' THEN
            IF grant_row.stop_ref IS NOT NULL THEN RETURN 'ok'; END IF;
            grant_row.stop_ref := p_ref;
        ELSE
            IF grant_row.checkpoint_ref IS NOT NULL THEN
                IF (grant_row.final_cursor, grant_row.used) = (p_final_cursor, p_final_consumed) THEN RETURN 'ok'; END IF;
                RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
            END IF;
            IF p_final_cursor > cursor_row.ack_seq OR (p_final_cursor = 0 AND p_final_consumed <> 0)
                OR p_final_consumed NOT BETWEEN grant_row.used AND grant_row.amount
                OR EXISTS (SELECT 1 FROM fleet_accounting.usage_event u
                    WHERE (u.chain_id, u.agent_incarnation) = (p_chain, p_incarnation)
                        AND (u.grant_id, u.subscription_id, u.epoch) = (p_grant, p_sub, p_epoch)
                        AND u.seq > p_final_cursor) THEN
                RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
            END IF;
            debit := p_final_consumed - grant_row.used;
            IF bucket.spent > 9223372036854775807 - debit THEN RAISE SQLSTATE 'F0701' USING MESSAGE = 'range'; END IF;
            grant_row.used := p_final_consumed;
            grant_row.checkpoint_ref := p_ref;
            grant_row.final_cursor := p_final_cursor;
        END IF;
    END IF;

    -- The first proof moves the old remainder to quarantine. A checkpoint
    -- consumes its delta from that hold; only close releases the final rest.
    IF NOT grant_row.quarantined THEN moved := remaining; END IF;
    UPDATE fleet_accounting.byte_grant g SET used = grant_row.used, quarantined = true,
        stop_ref = grant_row.stop_ref, checkpoint_ref = grant_row.checkpoint_ref,
        final_cursor = grant_row.final_cursor, closed = grant_row.closed
        WHERE g.id = p_grant;
    IF NOT FOUND THEN RAISE EXCEPTION 'reconciliation grant write missing'; END IF;
    IF moved <> 0 OR debit <> 0 OR released <> 0 THEN
        UPDATE fleet_accounting.ledger l SET spent = l.spent + debit, reserved = l.reserved - moved,
            quarantined = l.quarantined + (moved - debit - released)
            WHERE (l.subscription_id, l.epoch) = (p_sub, p_epoch);
        IF NOT FOUND THEN RAISE EXCEPTION 'reconciliation ledger write missing'; END IF;
    END IF;
    RETURN 'ok';
EXCEPTION WHEN SQLSTATE 'F0701' THEN
    -- Refusals unwind speculative cursor creation as well as balance writes.
    -- Other failures escape and must not be reported as committed success.
    IF SQLERRM NOT IN ('invalid', 'range', 'scope', 'stale', 'conflict') THEN RAISE; END IF;
    RETURN SQLERRM;
END;
$$;

REVOKE EXECUTE ON FUNCTION fleet_accounting.reconcile_grant(text, uuid, uuid, bigint, uuid, uuid, uuid, bigint, uuid, text, bigint, bigint) FROM PUBLIC;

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
        IF item.grant_id IS NOT NULL AND (grant_row.checkpoint_ref IS NOT NULL OR grant_row.closed) THEN
            RAISE SQLSTATE 'F0701' USING MESSAGE = 'conflict';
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
