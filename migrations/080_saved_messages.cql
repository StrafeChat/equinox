-- Messages a person saved for later, privately, each with an optional reminder. Only which
-- message, never what it says: clients fetch it like any other, so an end-to-end encrypted
-- one stays that and a deleted one is gone from here too. reminded_at is when the reminder
-- in remind_at went off.
CREATE TABLE IF NOT EXISTS saved_messages (
    user_id bigint,
    message_id bigint,
    room_id bigint,
    saved_at timestamp,
    remind_at timestamp,
    reminded_at timestamp,
    PRIMARY KEY (user_id, message_id)
);

-- Reminders to come, by the UTC hour they fall in. A row whose time no longer matches the
-- saved message's remind_at is stale (changed, cancelled, removed) and is dropped when due.
CREATE TABLE IF NOT EXISTS saved_message_reminders (
    bucket text,
    remind_at timestamp,
    user_id bigint,
    message_id bigint,
    PRIMARY KEY (bucket, remind_at, user_id, message_id)
);
