-- Parent only: run in same isolated session as unlimited_before.sql, after candidate.
DO $$
DECLARE
    f constant uuid := 'ce000000-0000-4000-8000-000000000012';
    u constant uuid := 'ce000000-0000-4000-8000-000000000011';
    z constant uuid := 'ce000000-0000-4000-8000-000000000013';
    unknown_sub constant uuid := 'ce000000-0000-4000-8000-000000000014';
    key constant uuid := 'ce000000-0000-4000-8000-000000000015';
    g uuid;
    outcome text;
    old_event jsonb;
    e2 jsonb;
    e3 jsonb;
    e4 jsonb;
BEGIN
    SELECT id INTO STRICT g FROM fleet_accounting.byte_grant WHERE subscription_id = f;
    old_event := pg_temp.usage_sample(1, f, 1, 0, g);
    PERFORM pg_temp.check_usage(1, jsonb_build_array(old_event), 'ok', 1, 'pre-upgrade replay');

    IF fleet_accounting.open_unlimited_ledger(u, 3, 7) IS DISTINCT FROM 'ok' OR
       fleet_accounting.open_unlimited_ledger(u, 3, 7) IS DISTINCT FROM 'ok' OR
       fleet_accounting.open_unlimited_ledger(f, 3, 2) IS DISTINCT FROM 'conflict' OR
       fleet_accounting.open_ledger(u, 3, 99, 7) IS DISTINCT FROM 'conflict' OR
       fleet_accounting.open_ledger(z, 3, 0, 0) IS DISTINCT FROM 'ok' OR
       fleet_accounting.open_unlimited_ledger(z, 3, 0) IS DISTINCT FROM 'conflict' THEN
        RAISE EXCEPTION 'seed must preserve a single bucket, including finite zero';
    END IF;
    SELECT c.outcome INTO STRICT outcome FROM fleet_accounting.claim_bytes(u,
        'ce000000-0000-4000-8000-000000000001', 'ce000000-0000-4000-8000-000000000002',
        'ce000000-0000-4000-8000-000000000003', 7, 'ce000000-0000-4000-8000-000000000004',
        key, 3, 4, 3, 99, true, -1, 100) c;
    IF outcome IS DISTINCT FROM 'conflict' OR EXISTS (SELECT 1 FROM fleet_accounting.byte_grant WHERE subscription_id = u) THEN
        RAISE EXCEPTION 'unlimited bucket yielded a grant or pending receipt';
    END IF;

    e2 := pg_temp.usage_sample(2, u, 2, 1);
    e3 := pg_temp.usage_sample(3, f, 1, 1, g);
    e4 := pg_temp.usage_sample(4, u, 0);
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, unknown_sub, 1)), 'stale', NULL, 'unseeded bucket');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, u, 1, 0, NULL, 4)), 'stale', NULL, 'wrong unlimited epoch');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, u, 1, 0, g)), 'conflict', NULL, 'unlimited with a grant');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, f, 1)), 'conflict', NULL, 'grantless finite');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, z, 0)), 'conflict', NULL, 'grantless finite zero');
    PERFORM pg_temp.check_usage(3, jsonb_build_array(e3), 'conflict', NULL, 'gap after upgrade');
    PERFORM pg_temp.check_usage(1, jsonb_build_array(old_event, e2, e3, pg_temp.usage_sample(4, f, 1)),
        'conflict', NULL, 'committed prefix plus writes and invalid suffix');
    IF EXISTS (SELECT 1 FROM fleet_accounting.usage_event WHERE seq > 1) OR
       (SELECT ack_seq FROM fleet_accounting.usage_cursor) IS DISTINCT FROM 1::bigint OR
       (SELECT spent FROM fleet_accounting.ledger WHERE subscription_id = u) IS DISTINCT FROM 7::bigint OR
       (SELECT (spent, reserved, quarantined) FROM fleet_accounting.ledger WHERE subscription_id = f)
            IS DISTINCT FROM ROW(2::bigint, 3::bigint, 0::bigint) OR
       (SELECT used FROM fleet_accounting.byte_grant WHERE id = g) IS DISTINCT FROM 1::bigint THEN
        RAISE EXCEPTION 'bad suffix changed cursor, events or balances';
    END IF;
    PERFORM pg_temp.check_usage(1, jsonb_build_array(old_event, e2, e3, e4), 'ok', 4, 'corrected mixed batch');
END;
$$;

-- Another autocommitted call following the successful mixed batch.
DO $$
DECLARE
    f constant uuid := 'ce000000-0000-4000-8000-000000000012';
    u constant uuid := 'ce000000-0000-4000-8000-000000000011';
    g uuid;
    e2 jsonb;
BEGIN
    SELECT id INTO STRICT g FROM fleet_accounting.byte_grant WHERE subscription_id = f;
    e2 := pg_temp.usage_sample(2, u, 2, 1);
    PERFORM pg_temp.check_usage(2, jsonb_build_array(e2), 'ok', 4, 'lost ACK with old prefix');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, u, 1, 2)), 'conflict', NULL, 'direction change');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(jsonb_set(e2, '{observed_at_ns}', '101')), 'conflict', NULL, 'time change');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(jsonb_set(e2, '{local_id}', '"bG9jYWw="')), 'conflict', NULL, 'local ID change');
    PERFORM pg_temp.check_usage(2, jsonb_build_array(pg_temp.usage_sample(2, f, 2, 1, g)), 'conflict', NULL, 'cross-mode replay');
    PERFORM pg_temp.check_usage(5, jsonb_build_array(pg_temp.usage_sample(5, u, 9223372036854775807)), 'range', NULL, 'spent overflow');

    IF (SELECT (quota, spent, reserved, quarantined) FROM fleet_accounting.ledger WHERE subscription_id = u)
            IS DISTINCT FROM ROW(NULL::bigint, 10::bigint, 0::bigint, 0::bigint) OR
       (SELECT (spent, reserved, quarantined) FROM fleet_accounting.ledger WHERE subscription_id = f)
            IS DISTINCT FROM ROW(4::bigint, 1::bigint, 0::bigint) OR
       (SELECT used FROM fleet_accounting.byte_grant WHERE id = g) IS DISTINCT FROM 3::bigint OR
       (SELECT ack_seq FROM fleet_accounting.usage_cursor) IS DISTINCT FROM 4::bigint OR
       (SELECT count(*) FROM fleet_accounting.usage_event) <> 4 OR
       (SELECT count(*) FROM fleet_accounting.usage_event WHERE subscription_id = u AND grant_id IS NULL) <> 2 THEN
        RAISE EXCEPTION 'mixed or repeated batch corrupted durable accounting';
    END IF;
END;
$$;
