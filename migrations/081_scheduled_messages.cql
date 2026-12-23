-- Messages a person wrote to be sent later. content is the text of one for a plaintext room.
-- For an end-to-end encrypted room it is encrypted to the person's own devices, one of which
-- sends the message when it is due, and the server cannot read it. A row lives until its
-- message is sent or cancelled. Every write is conditional on rev, so a message is sent once.
CREATE TABLE IF NOT EXISTS scheduled_messages (
    user_id bigint,
    id bigint,
    room_id bigint,
    encrypted boolean,
    content text,
    reply_to_id bigint,
    reply_mention boolean,
    attachments text,
    send_at timestamp,
    created_at timestamp,
    state text,
    state_at timestamp,
    refusal text,
    rev int,
    PRIMARY KEY (user_id, id)
);

-- What is due when, by UTC hour. A row whose time is no longer the message's is stale and is
-- dropped when due.
CREATE TABLE IF NOT EXISTS scheduled_message_queue (
    bucket text,
    send_at timestamp,
    user_id bigint,
    id bigint,
    PRIMARY KEY (bucket, send_at, user_id, id)
);
