-- E08 published usage evidence. One immutable row per previously published
-- projection (by protected_ref) holding confirmed directional usage and the
-- reporter roster that covered it. A row is data: it carries no plaintext
-- config, credential, key, user URL or cryptography, and is not owner
-- authority, configuration or an entitlement. Requires schema 0300; nothing is
-- inserted or backfilled on upgrade, and existing objects are never adopted.
-- Readers MUST join published_projection through the full protected_ref key AND
-- object_id, not the reference alone.

-- Validates the reporters roster as stored in jsonb (object key order and
-- duplicate wire keys are not observable). Nested CASE guards every cast, so
-- malformed input returns false and never raises.
CREATE FUNCTION fleet_feed.valid_usage_reporters(reporters pg_catalog.jsonb)
RETURNS pg_catalog.bool
LANGUAGE sql IMMUTABLE STRICT SECURITY INVOKER
SET search_path = pg_catalog, pg_temp
AS $$
SELECT CASE
    WHEN pg_catalog.jsonb_typeof(reporters) OPERATOR(pg_catalog.<>) 'array' THEN false
    WHEN pg_catalog.jsonb_array_length(reporters) OPERATOR(pg_catalog.=) 0 THEN false
    WHEN EXISTS (
        SELECT 1
        FROM pg_catalog.jsonb_array_elements(reporters) AS e(v)
        WHERE NOT (
            CASE
                WHEN pg_catalog.jsonb_typeof(e.v) OPERATOR(pg_catalog.<>) 'object' THEN false
                WHEN NOT (e.v OPERATOR(pg_catalog.?&)
                    ARRAY['chain', 'incarnation', 'node', 'assignment', 'generation', 'min_ack']::pg_catalog.text[]) THEN false
                WHEN (SELECT pg_catalog.count(*) FROM pg_catalog.jsonb_object_keys(e.v)) OPERATOR(pg_catalog.<>) 6 THEN false
                ELSE
                    pg_catalog.jsonb_typeof(e.v OPERATOR(pg_catalog.->) 'chain') OPERATOR(pg_catalog.=) 'string'
                    AND ((e.v OPERATOR(pg_catalog.->>) 'chain') COLLATE pg_catalog."C")
                        OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
                    AND pg_catalog.jsonb_typeof(e.v OPERATOR(pg_catalog.->) 'incarnation') OPERATOR(pg_catalog.=) 'string'
                    AND ((e.v OPERATOR(pg_catalog.->>) 'incarnation') COLLATE pg_catalog."C")
                        OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
                    AND pg_catalog.jsonb_typeof(e.v OPERATOR(pg_catalog.->) 'node') OPERATOR(pg_catalog.=) 'string'
                    AND ((e.v OPERATOR(pg_catalog.->>) 'node') COLLATE pg_catalog."C")
                        OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
                    AND pg_catalog.jsonb_typeof(e.v OPERATOR(pg_catalog.->) 'assignment') OPERATOR(pg_catalog.=) 'string'
                    AND ((e.v OPERATOR(pg_catalog.->>) 'assignment') COLLATE pg_catalog."C")
                        OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
                    AND CASE
                        WHEN pg_catalog.jsonb_typeof(e.v OPERATOR(pg_catalog.->) 'generation') OPERATOR(pg_catalog.<>) 'number' THEN false
                        ELSE (e.v OPERATOR(pg_catalog.->) 'generation')::pg_catalog.numeric
                                 OPERATOR(pg_catalog.>=) 0::pg_catalog.numeric
                             AND (e.v OPERATOR(pg_catalog.->) 'generation')::pg_catalog.numeric
                                 OPERATOR(pg_catalog.<=) 9223372036854775807::pg_catalog.numeric
                             AND (e.v OPERATOR(pg_catalog.->) 'generation')::pg_catalog.numeric
                                 OPERATOR(pg_catalog.=) pg_catalog.trunc((e.v OPERATOR(pg_catalog.->) 'generation')::pg_catalog.numeric)
                    END
                    AND CASE
                        WHEN pg_catalog.jsonb_typeof(e.v OPERATOR(pg_catalog.->) 'min_ack') OPERATOR(pg_catalog.<>) 'number' THEN false
                        ELSE (e.v OPERATOR(pg_catalog.->) 'min_ack')::pg_catalog.numeric
                                 OPERATOR(pg_catalog.>=) 1::pg_catalog.numeric
                             AND (e.v OPERATOR(pg_catalog.->) 'min_ack')::pg_catalog.numeric
                                 OPERATOR(pg_catalog.<=) 9223372036854775807::pg_catalog.numeric
                             AND (e.v OPERATOR(pg_catalog.->) 'min_ack')::pg_catalog.numeric
                                 OPERATOR(pg_catalog.=) pg_catalog.trunc((e.v OPERATOR(pg_catalog.->) 'min_ack')::pg_catalog.numeric)
                    END
            END
        )
    ) THEN false
    -- Reached only when every element is structurally valid.
    WHEN EXISTS (
        SELECT 1
        FROM pg_catalog.jsonb_array_elements(reporters) AS d(v)
        GROUP BY (d.v OPERATOR(pg_catalog.->>) 'chain'), (d.v OPERATOR(pg_catalog.->>) 'incarnation')
        HAVING pg_catalog.count(*) OPERATOR(pg_catalog.>) 1
    ) THEN false
    ELSE true
END
$$;

CREATE TABLE fleet_feed.published_usage (
    protected_ref uuid PRIMARY KEY REFERENCES fleet_feed.published_projection (protected_ref),
    epoch bigint NOT NULL,
    -- C0 UnsignedDecimal strings, deliberately not numeric.
    authority_watermark text COLLATE pg_catalog."C" NOT NULL,
    quota_bytes text COLLATE pg_catalog."C",
    pending_duration_ms text COLLATE pg_catalog."C",
    -- Exact whole nanoseconds; no typmod so nothing is rounded on input.
    as_of_ns numeric NOT NULL,
    valid_until_ns numeric NOT NULL,
    expires_at_ns numeric,
    up_bytes bigint NOT NULL,
    down_bytes bigint NOT NULL,
    observed_at_ns bigint NOT NULL,
    reporters jsonb NOT NULL,
    CONSTRAINT published_usage_epoch_nonneg CHECK (epoch OPERATOR(pg_catalog.>=) 0),
    CONSTRAINT published_usage_authority_watermark_c0 CHECK (
        authority_watermark OPERATOR(pg_catalog.~) '^(?:0|[1-9][0-9]*)$'),
    CONSTRAINT published_usage_quota_bytes_c0 CHECK (
        quota_bytes IS NULL OR quota_bytes OPERATOR(pg_catalog.~) '^[1-9][0-9]*$'),
    CONSTRAINT published_usage_pending_duration_ms_c0 CHECK (
        pending_duration_ms IS NULL OR pending_duration_ms OPERATOR(pg_catalog.~) '^[1-9][0-9]*$'),
    CONSTRAINT published_usage_pending_expiry_exclusive CHECK (
        pending_duration_ms IS NULL OR expires_at_ns IS NULL),
    CONSTRAINT published_usage_as_of_ns_exact CHECK (
        as_of_ns OPERATOR(pg_catalog.<>) 'NaN'::pg_catalog.numeric
        AND as_of_ns OPERATOR(pg_catalog.>=) 0::pg_catalog.numeric
        AND as_of_ns OPERATOR(pg_catalog.<=) 253402300799999999999::pg_catalog.numeric
        AND as_of_ns OPERATOR(pg_catalog.=) pg_catalog.trunc(as_of_ns)),
    CONSTRAINT published_usage_valid_until_ns_exact CHECK (
        valid_until_ns OPERATOR(pg_catalog.<>) 'NaN'::pg_catalog.numeric
        AND valid_until_ns OPERATOR(pg_catalog.>=) 0::pg_catalog.numeric
        AND valid_until_ns OPERATOR(pg_catalog.<=) 253402300799999999999::pg_catalog.numeric
        AND valid_until_ns OPERATOR(pg_catalog.=) pg_catalog.trunc(valid_until_ns)),
    CONSTRAINT published_usage_expires_at_ns_exact CHECK (
        expires_at_ns IS NULL OR (
            expires_at_ns OPERATOR(pg_catalog.<>) 'NaN'::pg_catalog.numeric
            AND expires_at_ns OPERATOR(pg_catalog.>=) 0::pg_catalog.numeric
            AND expires_at_ns OPERATOR(pg_catalog.<=) 253402300799999999999::pg_catalog.numeric
            AND expires_at_ns OPERATOR(pg_catalog.=) pg_catalog.trunc(expires_at_ns))),
    CONSTRAINT published_usage_as_of_before_valid_until CHECK (
        as_of_ns OPERATOR(pg_catalog.<) valid_until_ns),
    CONSTRAINT published_usage_expiry_after_as_of CHECK (
        expires_at_ns IS NULL OR expires_at_ns OPERATOR(pg_catalog.>) as_of_ns),
    CONSTRAINT published_usage_bytes_nonneg CHECK (
        up_bytes OPERATOR(pg_catalog.>=) 0 AND down_bytes OPERATOR(pg_catalog.>=) 0),
    -- Promote to numeric before summing so the sum cannot overflow.
    CONSTRAINT published_usage_bytes_sum CHECK (
        up_bytes::pg_catalog.numeric OPERATOR(pg_catalog.+) down_bytes::pg_catalog.numeric
            OPERATOR(pg_catalog.<=) 9223372036854775807::pg_catalog.numeric),
    CONSTRAINT published_usage_observed_at_ns CHECK (
        observed_at_ns OPERATOR(pg_catalog.>=) 0
        AND observed_at_ns::pg_catalog.numeric OPERATOR(pg_catalog.<=) as_of_ns),
    CONSTRAINT published_usage_reporters_valid CHECK (
        fleet_feed.valid_usage_reporters(reporters) IS TRUE)
);

CREATE TRIGGER published_usage_immutable
    BEFORE UPDATE OR DELETE OR TRUNCATE ON fleet_feed.published_usage
    FOR EACH STATEMENT EXECUTE FUNCTION fleet_feed.reject_publication_mutation();

-- No grants here. A later provisioning step gives the E08 writer INSERT and
-- SELECT on the table plus EXECUTE on the validator.
REVOKE ALL ON TABLE fleet_feed.published_usage FROM PUBLIC;
REVOKE ALL ON FUNCTION fleet_feed.valid_usage_reporters(pg_catalog.jsonb) FROM PUBLIC;
