-- Room webhooks (Discord-compatible incoming webhooks) and, for the bridges that follow, the
-- tables masquerade needs. One migration for both, so a bridge release needs no schema step.
-- Additive. internal/modules/webhooks is the module; .worktrees/webhooks-spec/spec.md the design.
--
-- Apply it before starting API binaries that know the new message columns: every message read
-- selects them (as with 051's embeds).
--
-- (052 is taken by the Go data migration 052_embed_links_permission in spaces/backfill.go;
-- 054 is left for parallel work.)

-- The webhook or bridge that posted a message, and the identity it posted as (JSON: {"k":
-- "webhook"|"bridge", "name", "avatar" (the source URL, never a proxy URL), ...}). For a
-- webhook message sender_id is the webhook's id too: sender_id is a user id unless it equals
-- webhook_id.
ALTER TABLE messages ADD webhook_id bigint;
ALTER TABLE messages ADD masquerade text;

-- A webhook (type 1) or a bridge (type 4). token_hash is hex(sha256(token)); the token itself
-- is shown once, at creation and at reset, and never stored.
CREATE TABLE IF NOT EXISTS webhooks (
    id bigint PRIMARY KEY,
    type int,
    space_id bigint,
    room_id bigint,
    name text,
    avatar text,
    token_hash text,
    creator_id bigint,
    application_id bigint,
    mass_mentions boolean,
    platform text,
    platform_name text,
    remote text,
    driver text,
    settings text,
    state text,
    state_reason text,
    created_at timestamp,
    updated_at timestamp,
    last_used_at timestamp
);
CREATE TABLE IF NOT EXISTS webhooks_by_room (room_id bigint, id bigint, type int, PRIMARY KEY ((room_id), id));
CREATE TABLE IF NOT EXISTS webhooks_by_space (space_id bigint, id bigint, room_id bigint, type int, PRIMARY KEY ((space_id), id));
CREATE TABLE IF NOT EXISTS webhooks_by_application (application_id bigint, id bigint, PRIMARY KEY ((application_id), id));

-- Bridges (masquerade): a stable identity per (bridge, external user). Rows are written USING
-- TTL (BRIDGE_PUPPET_TTL_DAYS, default 90) and rewritten on every use, so a puppet idle that
-- long is forgotten by the database itself. lookalike_* is the space member whose name the
-- puppet's matches ("Not the Strafe account @x"), worked out when the name changes.
CREATE TABLE IF NOT EXISTS bridge_puppets (
    bridge_id bigint,
    external_user_id text,
    puppet_id bigint,
    name text,
    avatar text,
    bot boolean,
    profile_url text,
    last_seen_at timestamp,
    lookalike_id bigint,
    lookalike_name text,
    PRIMARY KEY ((bridge_id), external_user_id)
);
CREATE TABLE IF NOT EXISTS bridge_puppets_by_id (puppet_id bigint PRIMARY KEY, bridge_id bigint, external_user_id text);

-- Moderators' blocks of bridged people, by external user id so a block outlives the puppet's
-- expiry (a new puppet for the same person is still blocked). No TTL: until unblocked or the
-- bridge goes.
CREATE TABLE IF NOT EXISTS bridge_blocks (
    bridge_id bigint,
    external_user_id text,
    puppet_id bigint,
    name text,
    blocked_at timestamp,
    blocked_by bigint,
    reason text,
    PRIMARY KEY ((bridge_id), external_user_id)
);

-- External <-> Strafe message ids, ids only, both directions; rows are written USING TTL
-- (BRIDGE_MAP_TTL_DAYS, default 30).
CREATE TABLE IF NOT EXISTS bridge_message_map (
    bridge_id bigint,
    external_message_id text,
    part int,
    room_id bigint,
    message_id bigint,
    direction text,
    puppet_id bigint,
    PRIMARY KEY ((bridge_id, external_message_id), part)
);
CREATE TABLE IF NOT EXISTS bridge_message_map_by_message (
    room_id bigint,
    message_id bigint,
    bridge_id bigint,
    external_message_id text,
    part int,
    PRIMARY KEY ((room_id, message_id), bridge_id, external_message_id, part)
);
-- Every entry of one bridge, so deleting the bridge (or forgetting one bridged person) takes
-- its entries at once instead of waiting for the TTL. puppet_id is 0 for a Strafe message
-- copied out (user_id is then its author); same TTL.
CREATE TABLE IF NOT EXISTS bridge_message_map_by_bridge (
    bridge_id bigint,
    puppet_id bigint,
    message_id bigint,
    external_message_id text,
    part int,
    room_id bigint,
    user_id bigint,
    PRIMARY KEY ((bridge_id), puppet_id, message_id, external_message_id, part)
);
-- A person's mapped copies per bridge (for BRIDGE_OPTOUT), same TTL.
CREATE TABLE IF NOT EXISTS bridge_message_map_by_author (
    bridge_id bigint,
    user_id bigint,
    message_id bigint,
    external_message_id text,
    part int,
    PRIMARY KEY ((bridge_id, user_id), message_id, external_message_id, part)
);

-- Bridge consent: a person's per-space choice ('allow' | 'deny'), their account default
-- (null | 'deny') and the space's mode (null = opt-out | 'optin').
CREATE TABLE IF NOT EXISTS bridge_consent (
    space_id bigint,
    user_id bigint,
    state text,
    updated_at timestamp,
    PRIMARY KEY ((space_id), user_id)
);
ALTER TABLE users ADD bridge_consent text;
ALTER TABLE spaces ADD bridge_consent_mode text;
