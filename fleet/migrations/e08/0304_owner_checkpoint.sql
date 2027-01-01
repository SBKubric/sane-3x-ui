-- E08 independent current-owner checkpoint. Operator-only authority metadata
-- written by a trusted external writer that is separate from the publication
-- and service roles. Rows are never inferred from, backfilled from or joined
-- by foreign key to 0300 through 0303; nothing is inserted on upgrade. The
-- highest sequence_no for an exact (account, subscription, bearer revision,
-- representation) scope is the only current record. A withdrawal is final for
-- that scope even if a later record appears. The external writer owns fenced
-- monotone sequencing, independent approval, refresh and retirement. Evidence
-- is canonical private metadata, NOT signed or encrypted; trust comes from the
-- database and the separately permissioned writer. It may hold the profile
-- runtime digest, but never a bearer digest, raw config, keys, credentials,
-- bearer values or client configuration. Requires schemas 0300 through 0303.

CREATE TABLE fleet_feed.owner_checkpoint (
    account_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    bearer_revision text COLLATE pg_catalog."C" NOT NULL,
    representation text COLLATE pg_catalog."C" NOT NULL,
    sequence_no bigint NOT NULL,
    withdrawn boolean NOT NULL,
    evidence bytea NULL,
    PRIMARY KEY (account_id, subscription_id, bearer_revision, representation, sequence_no),
    CONSTRAINT owner_checkpoint_account_id_c0 CHECK (
        (account_id::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT owner_checkpoint_subscription_id_c0 CHECK (
        (subscription_id::pg_catalog.text COLLATE pg_catalog."C")
            OPERATOR(pg_catalog.~) '^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    CONSTRAINT owner_checkpoint_identities_distinct CHECK (
        account_id OPERATOR(pg_catalog.<>) subscription_id),
    CONSTRAINT owner_checkpoint_bearer_revision_c0 CHECK (
        bearer_revision OPERATOR(pg_catalog.~) '^(?:0|[1-9][0-9]*)$'),
    CONSTRAINT owner_checkpoint_representation_nonblank CHECK (
        pg_catalog.btrim(representation,
            E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')
            OPERATOR(pg_catalog.<>) ''),
    CONSTRAINT owner_checkpoint_sequence_positive CHECK (
        sequence_no OPERATOR(pg_catalog.>) 0),
    CONSTRAINT owner_checkpoint_evidence_shape CHECK (
        (withdrawn AND evidence IS NULL)
        OR (NOT withdrawn AND evidence IS NOT NULL
            AND pg_catalog.octet_length(evidence) OPERATOR(pg_catalog.>) 0
            AND pg_catalog.octet_length(evidence) OPERATOR(pg_catalog.<=) 4194304))
);

CREATE TRIGGER owner_checkpoint_immutable
    BEFORE UPDATE OR DELETE OR TRUNCATE ON fleet_feed.owner_checkpoint
    FOR EACH STATEMENT EXECUTE FUNCTION fleet_feed.reject_publication_mutation();

-- No grants here; role provisioning is out of scope. Only a privileged,
-- separated authority writer may insert; the service reader needs SELECT only.
REVOKE ALL ON TABLE fleet_feed.owner_checkpoint FROM PUBLIC;
