-- E08 bearer directory. Maps a server-keyed digest of a bearer to its account,
-- subscription and bearer revision. A row is data: it carries no raw bearer,
-- key, URL or subscriber material and is not an entitlement, account-enable
-- check or delivery authority. Requires schema 0300; there are no E02/E07
-- dependencies or cross-schema foreign keys. The privileged writer is trusted
-- as in 0300: it locks the catalog subscription, verifies the stable
-- account relation across generations and allocates increasing revisions in
-- its own authorized transaction. Nothing is inserted on upgrade.
-- Only UPDATE of revoked false -> true is permitted; rows are never deleted.
-- Ordinary DML protection only: owners and superusers are not constrained.

CREATE TABLE fleet_feed.bearer_credential (
    digest bytea PRIMARY KEY,
    account_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    -- C0 UnsignedDecimal string, deliberately not numeric or fixed width.
    bearer_revision text COLLATE pg_catalog."C" NOT NULL,
    revoked boolean NOT NULL DEFAULT false,
    UNIQUE (subscription_id, bearer_revision),
    CONSTRAINT bearer_credential_digest_len CHECK (
        pg_catalog.octet_length(digest) OPERATOR(pg_catalog.=) 32),
    CONSTRAINT bearer_credential_account_id_c0 CHECK (
        (account_id::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT bearer_credential_subscription_id_c0 CHECK (
        (subscription_id::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT bearer_credential_ids_distinct CHECK (
        account_id OPERATOR(pg_catalog.<>) subscription_id),
    CONSTRAINT bearer_credential_bearer_revision_c0 CHECK (
        bearer_revision OPERATOR(pg_catalog.~) '^(?:0|[1-9][0-9]*)$')
);

-- At most one live generation per subscription and per account.
CREATE UNIQUE INDEX bearer_live_subscription
    ON fleet_feed.bearer_credential (subscription_id) WHERE NOT revoked;
CREATE UNIQUE INDEX bearer_live_account
    ON fleet_feed.bearer_credential (account_id) WHERE NOT revoked;

-- History lookups: ordered by decimal length then C-collated text.
CREATE INDEX bearer_history_subscription
    ON fleet_feed.bearer_credential (
        subscription_id,
        pg_catalog.octet_length(bearer_revision),
        bearer_revision);
CREATE INDEX bearer_history_account
    ON fleet_feed.bearer_credential (account_id, subscription_id);

CREATE FUNCTION fleet_feed.reject_bearer_mutation()
RETURNS trigger LANGUAGE plpgsql SECURITY INVOKER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    IF TG_LEVEL OPERATOR(pg_catalog.=) 'ROW' AND TG_OP OPERATOR(pg_catalog.=) 'UPDATE'
       AND OLD.revoked IS NOT DISTINCT FROM false
       AND NEW.revoked IS NOT DISTINCT FROM true
       AND NEW.digest IS NOT DISTINCT FROM OLD.digest
       AND NEW.account_id IS NOT DISTINCT FROM OLD.account_id
       AND NEW.subscription_id IS NOT DISTINCT FROM OLD.subscription_id
       AND NEW.bearer_revision IS NOT DISTINCT FROM OLD.bearer_revision THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'immutable bearer credential';
END;
$$;

CREATE TRIGGER bearer_credential_immutable_row
    BEFORE UPDATE OR DELETE ON fleet_feed.bearer_credential
    FOR EACH ROW EXECUTE FUNCTION fleet_feed.reject_bearer_mutation();
CREATE TRIGGER bearer_credential_immutable_truncate
    BEFORE TRUNCATE ON fleet_feed.bearer_credential
    FOR EACH STATEMENT EXECUTE FUNCTION fleet_feed.reject_bearer_mutation();

-- No grants here. A later provisioning step gives the trusted writer INSERT,
-- SELECT and UPDATE(revoked), and the reader SELECT only.
REVOKE ALL ON TABLE fleet_feed.bearer_credential FROM PUBLIC;
REVOKE ALL ON FUNCTION fleet_feed.reject_bearer_mutation() FROM PUBLIC;
