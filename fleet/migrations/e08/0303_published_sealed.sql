-- E08 protected publication storage. One immutable row per published usage
-- pair (by protected_ref) holding only the sealed ciphertext. The reference
-- alone never authorizes anything: readers MUST join published_projection and
-- published_usage with every coordinate bound. Requires schemas 0300 through
-- 0302; nothing is inserted, backfilled or adopted on upgrade, and existing
-- pairs are never retrofitted.

CREATE TABLE fleet_feed.published_sealed (
    protected_ref uuid PRIMARY KEY
        REFERENCES fleet_feed.published_usage (protected_ref),
    sealed bytea NOT NULL,
    CONSTRAINT published_sealed_length CHECK (
        pg_catalog.octet_length(sealed) OPERATOR(pg_catalog.>) 28
        AND pg_catalog.octet_length(sealed) OPERATOR(pg_catalog.<=) 4194332)
);

CREATE TRIGGER published_sealed_immutable
    BEFORE UPDATE OR DELETE OR TRUNCATE ON fleet_feed.published_sealed
    FOR EACH STATEMENT EXECUTE FUNCTION fleet_feed.reject_publication_mutation();

-- No grants here; role provisioning and key custody are out of scope.
REVOKE ALL ON TABLE fleet_feed.published_sealed FROM PUBLIC;
