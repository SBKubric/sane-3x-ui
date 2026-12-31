-- E08 publication index. Stores only immutable coordinates (opaque names and
-- references) of previously acknowledged, separately protected objects. A row
-- is data: it carries no plaintext config, wire content, credential, key, user
-- URL or cryptography, and is not owner authority or an entitlement.
-- Canonical lowercase input spelling is validated by the caller; UUID columns
-- are checked here for C0 version/variant after PostgreSQL normalization.
-- Codepoint-based blank checks below require a UTF8 database.
DO $$
BEGIN
    IF pg_catalog.current_setting('server_encoding') OPERATOR(pg_catalog.<>) 'UTF8' THEN
        RAISE EXCEPTION 'UTF8 database encoding required';
    END IF;
END;
$$;

CREATE SCHEMA fleet_feed;

CREATE TABLE fleet_feed.published_projection (
    account_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    -- C0 UnsignedDecimal strings, deliberately not uint64 and never cast to numeric.
    bearer_revision text COLLATE pg_catalog."C" NOT NULL,
    representation text COLLATE pg_catalog."C" NOT NULL,
    revision text COLLATE pg_catalog."C" NOT NULL,
    object_id text COLLATE pg_catalog."C" NOT NULL,
    -- Opaque reference to the immutable protected object; not authorizing material.
    protected_ref uuid NOT NULL,
    -- One pointer per logical revision within its scope; duplicates are refused.
    PRIMARY KEY (account_id, subscription_id, bearer_revision, representation, revision),
    UNIQUE (object_id),
    UNIQUE (protected_ref),
    CONSTRAINT published_projection_account_id_c0 CHECK (
        (account_id::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT published_projection_subscription_id_c0 CHECK (
        (subscription_id::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT published_projection_protected_ref_c0 CHECK (
        (protected_ref::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT published_projection_bearer_revision_c0 CHECK (
        bearer_revision OPERATOR(pg_catalog.~) '^(?:0|[1-9][0-9]*)$'),
    CONSTRAINT published_projection_revision_c0 CHECK (
        revision OPERATOR(pg_catalog.~) '^(?:0|[1-9][0-9]*)$'),
    -- Opaque, case-sensitive and nonblank. Blank means empty or made only of the
    -- Unicode White_Space set matching Go strings.TrimSpace, spelled as explicit
    -- codepoints (no locale classes). Nonblank values are stored untouched.
    CONSTRAINT published_projection_representation_nonblank CHECK (
        pg_catalog.btrim(representation,
            E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')
            OPERATOR(pg_catalog.<>) ''),
    CONSTRAINT published_projection_object_id_nonblank CHECK (
        pg_catalog.btrim(object_id,
            E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')
            OPERATOR(pg_catalog.<>) '')
);

CREATE FUNCTION fleet_feed.reject_publication_mutation()
RETURNS trigger LANGUAGE plpgsql SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'immutable publication';
END;
$$;

CREATE TRIGGER published_projection_immutable
    BEFORE UPDATE OR DELETE OR TRUNCATE ON fleet_feed.published_projection
    FOR EACH STATEMENT EXECUTE FUNCTION fleet_feed.reject_publication_mutation();

-- No grants here. A later provisioning step gives the ingestion role INSERT and
-- SELECT only, and the consumer role SELECT only.
REVOKE ALL ON SCHEMA fleet_feed FROM PUBLIC;
REVOKE ALL ON TABLE fleet_feed.published_projection FROM PUBLIC;
REVOKE ALL ON FUNCTION fleet_feed.reject_publication_mutation() FROM PUBLIC;
