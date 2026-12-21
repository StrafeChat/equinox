-- Durable regional ownership for periodic job claims and exclusive leases (e.g. federation
-- outbox workers), plus cross-region federation replay-nonce deduplication.
-- Opt-in via REGIONAL_SCYLLA_LEASES=true; defaults remain the existing Redis helpers.
CREATE TABLE IF NOT EXISTS cluster_leases (
    name text PRIMARY KEY,
    owner_token text,
    generation bigint,
    lease_expires_at timestamp,
    updated_at timestamp
);

CREATE TABLE IF NOT EXISTS federation_nonces (
    domain text,
    nonce text,
    seen_at timestamp,
    PRIMARY KEY (domain, nonce)
);
