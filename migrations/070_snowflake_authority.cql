-- Durable regional snowflake node ownership and monotonic high-water authority.
-- Opt-in via REGIONAL_SCYLLA_ID_AUTHORITY=true; default remains the existing Redis allocator.
CREATE TABLE IF NOT EXISTS snowflake_nodes (
    node_id int PRIMARY KEY,
    owner_token text,
    generation bigint,
    lease_expires_at timestamp,
    last_ms bigint,
    last_seq int,
    updated_at timestamp
);
