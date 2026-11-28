-- Announcement rooms (Discord's announcement channels) and message forwarding.
--
-- An announcement room is a space text room with `announcement` set: other spaces follow it
-- (a type-2 "follower" webhook in their room, naming the source in source_*), and a message
-- reaches them only when someone presses Publish. announcement_followers is the source's list
-- of who follows it (domain '' = this instance; otherwise the follower's instance and its
-- webhook id there). crosspost_copies maps a published message to the copies it made here, so
-- an edit or delete of the original reaches them; `source` is "<domain>/<room id>/<message id>"
-- of the original as the instance that hosts it names it.
--
-- messages.flags is Discord's message flags (1 published, 2 a published copy, 16384 has a
-- forwarded snapshot); reference is the JSON message_reference (a copy's original, a forward's
-- source); snapshot is the JSON copy a forward carries. All additive.

ALTER TABLE rooms ADD announcement boolean;

ALTER TABLE messages ADD flags int;
ALTER TABLE messages ADD reference text;
ALTER TABLE messages ADD snapshot text;

ALTER TABLE webhooks ADD source_space_id bigint;
ALTER TABLE webhooks ADD source_room_id bigint;
ALTER TABLE webhooks ADD source_domain text;

CREATE TABLE IF NOT EXISTS announcement_followers (
    source_room_id bigint,
    domain text,
    webhook_id bigint,
    target_room_id bigint,
    target_space_id bigint,
    created_at timestamp,
    PRIMARY KEY ((source_room_id), domain, webhook_id)
);

CREATE TABLE IF NOT EXISTS crosspost_copies (
    source text,
    webhook_id bigint,
    room_id bigint,
    message_id bigint,
    PRIMARY KEY ((source), webhook_id)
);
