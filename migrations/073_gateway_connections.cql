-- Durable cross-region per-account gateway connection ownership with partition-level
-- SERIAL fencing via static version. Cosmetic presence/activity remains regional in
-- Redis; this table enforces the global per-account connection cap across regions.
-- Opt-in via REGIONAL_SCYLLA_LIMITS=true (defaults false).
CREATE TABLE IF NOT EXISTS gateway_user_connections (
    user_id bigint,
    node_id text,
    version bigint static,
    conn_count int,
    lease_expires_at timestamp,
    updated_at timestamp,
    PRIMARY KEY (user_id, node_id)
);
