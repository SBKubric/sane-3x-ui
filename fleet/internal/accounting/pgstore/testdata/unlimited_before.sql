-- Parent only: fresh isolated PostgreSQL 17 database with 0200 + 0201.
-- Keep this session open through the after script for its temporary helpers.
CREATE FUNCTION pg_temp.check_usage(
    p_first_seq bigint, p_events jsonb, p_outcome text, p_ack bigint, p_label text
) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    r record;
BEGIN
    SELECT * INTO STRICT r FROM fleet_accounting.apply_usage(
        'ce000000-0000-4000-8000-000000000001', 'ce000000-0000-4000-8000-000000000002',
        'ce000000-0000-4000-8000-000000000003', 7, 'ce000000-0000-4000-8000-000000000004',
        p_first_seq, p_events);
    IF (r.outcome, r.ack_seq) IS DISTINCT FROM (p_outcome, p_ack) THEN
        RAISE EXCEPTION '%: got (%, %), expected (%, %)', p_label, r.outcome, r.ack_seq, p_outcome, p_ack;
    END IF;
END;
$$;

CREATE FUNCTION pg_temp.usage_sample(
    p_seq bigint, p_sub uuid, p_up bigint, p_down bigint DEFAULT 0, p_grant uuid DEFAULT NULL, p_epoch bigint DEFAULT 3
) RETURNS jsonb LANGUAGE sql AS $$
    SELECT jsonb_strip_nulls(jsonb_build_object('seq', p_seq, 'subscription_id', p_sub, 'local_id', 'bG9jYWwA',
        'epoch', p_epoch, 'up_bytes', p_up, 'down_bytes', p_down, 'observed_at_ns', 100, 'grant_id', p_grant));
$$;

-- Keep an existing finite debit, not just an empty 0201 schema.
DO $$
DECLARE
    s constant uuid := 'ce000000-0000-4000-8000-000000000012';
    g record;
BEGIN
    IF fleet_accounting.open_ledger(s, 3, 10, 1) <> 'ok' THEN RAISE EXCEPTION 'fixture seed'; END IF;
    SELECT * INTO STRICT g FROM fleet_accounting.claim_bytes(s,
        'ce000000-0000-4000-8000-000000000001', 'ce000000-0000-4000-8000-000000000002',
        'ce000000-0000-4000-8000-000000000003', 7, 'ce000000-0000-4000-8000-000000000004',
        'ce000000-0000-4000-8000-000000000005', 3, 4, 3, 10, true, -1, 100);
    IF (g.outcome, g.granted) IS DISTINCT FROM ('ok'::text, 4::bigint) THEN RAISE EXCEPTION 'fixture grant'; END IF;
    PERFORM pg_temp.check_usage(1, jsonb_build_array(pg_temp.usage_sample(1, s, 1, 0, g.grant_id)), 'ok', 1, 'pre-upgrade finite debit');
END;
$$;
