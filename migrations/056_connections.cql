-- Connections: verified links from an account to an identity elsewhere (a domain, a fediverse
-- account, a Bluesky handle, a GitHub or Discord account). Additive; nothing else reads these
-- tables. internal/modules/connections is the module; .worktrees/connections-spec/spec.md the
-- design. No third-party token is ever stored: an OAuth provider's token is used once to read the
-- identity and dropped.

-- One row per connection. proof is the public proof token a re-check looks for (domain only; it
-- is published by the owner anyway, so it is not a secret). misses counts re-checks in a row that
-- found no proof: two make the connection unverified.
CREATE TABLE IF NOT EXISTS user_connections (
    user_id bigint,
    provider text,
    external_id text,
    name text,
    url text,
    method text,
    status text,
    visibility text,
    position int,
    proof text,
    misses int,
    verified_at timestamp,
    checked_at timestamp,
    created_at timestamp,
    PRIMARY KEY ((user_id), provider, external_id)
);

-- The one-account-per-identity claim, written with IF NOT EXISTS so two accounts can't both say
-- they are the same fediverse account.
CREATE TABLE IF NOT EXISTS connections_by_external (
    provider text,
    external_id text,
    user_id bigint,
    PRIMARY KEY ((provider, external_id))
);

-- The weekly re-check's work list: public proofs (domain, fediverse), one bucket per weekday.
CREATE TABLE IF NOT EXISTS connections_recheck (
    bucket int,
    user_id bigint,
    provider text,
    external_id text,
    PRIMARY KEY ((bucket), user_id, provider, external_id)
);

-- Per-account settings: whether the public page at <web>/@<username> is on (off until the owner
-- turns it on; it shows the display name, avatar and the connections visible to everyone).
CREATE TABLE IF NOT EXISTS connection_settings (
    user_id bigint PRIMARY KEY,
    public_page boolean
);
