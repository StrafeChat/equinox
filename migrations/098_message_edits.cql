-- What a message said before it was edited (issue #91), in spaces that keep it. Every row carries a
-- TTL. written_at is when that text was written, so writing the same version twice is one row.
CREATE TABLE IF NOT EXISTS message_edits (
    room_id bigint,
    message_id bigint,
    written_at timestamp,
    sender_id bigint,
    plaintext text,
    PRIMARY KEY (room_id, message_id, written_at)
);
ALTER TABLE spaces ADD edit_history boolean;
