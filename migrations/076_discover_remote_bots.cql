-- Bots on Discover across instances: what peers told us they list, refreshed and replaced
-- with their spaces (discover_remote_listings, 048) and shaped like it. application_id and
-- bot_id are the ids of the instance the bot lives on; there may be no row for it here.
CREATE TABLE IF NOT EXISTS discover_remote_bots (
    bucket int,
    domain text,
    application_id bigint,
    bot_id bigint,
    name text,
    description text,
    icon text,
    username text,
    display_name text,
    avatar text,
    tagline text,
    tags list<text>,
    fetched_at timestamp,
    PRIMARY KEY ((bucket), domain, application_id)
);
