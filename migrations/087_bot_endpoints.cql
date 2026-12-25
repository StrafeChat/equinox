-- An address a bot is reached at over HTTP instead of a gateway connection (issue #74), checked
-- before it is stored. failing_since: when events began to be refused there, null while they are
-- not. The key that signs what is sent is worked out from the instance's own, never stored.
CREATE TABLE IF NOT EXISTS bot_endpoints (
    bot_id bigint PRIMARY KEY,
    application_id bigint,
    url text,
    events set<text>,
    failing_since timestamp,
    updated_at timestamp
);

-- What was sent there lately, for the bot's owner: what kind of thing and how it went, never who
-- or where it was about or what it said. Gone after three days.
CREATE TABLE IF NOT EXISTS bot_deliveries (
    bot_id bigint,
    id bigint,
    delivery_id bigint,
    kind text,
    name text,
    attempt int,
    status int,
    error text,
    detail text,
    ms int,
    at timestamp,
    retry_at timestamp,
    PRIMARY KEY (bot_id, id)
) WITH CLUSTERING ORDER BY (id DESC) AND default_time_to_live = 259200;
