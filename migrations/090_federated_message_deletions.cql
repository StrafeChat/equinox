-- A received delete may predate the first copy of a message. The origin may send
-- history long after the relay queue expires, so this record has no TTL. No body
-- or sender is retained, and one room's delete cannot suppress another room.
CREATE TABLE IF NOT EXISTS federated_message_deletions (
    origin_room_domain text,
    origin_room_id bigint,
    origin_domain text,
    origin_message_id bigint,
    PRIMARY KEY ((origin_room_domain, origin_room_id, origin_domain, origin_message_id))
);
