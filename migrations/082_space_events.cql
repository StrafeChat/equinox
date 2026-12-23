-- Events in a space. Every instance with a copy of the space keeps the events it was told
-- about; the space's origin is the one that decides. start_at and end_at are the first
-- occurrence of a weekly event, whose later ones are computed in its timezone. The counts are
-- copied from space_event_rsvps, rsvp_rev saying from which state of it.
CREATE TABLE IF NOT EXISTS space_events (
    space_id bigint,
    id bigint,
    creator_id bigint,
    title text,
    description text,
    start_at timestamp,
    end_at timestamp,
    timezone text,
    recurrence text,
    room_id bigint,
    location text,
    cover text,
    capacity int,
    on_discover boolean,
    going_count int,
    interested_count int,
    declined_count int,
    rsvp_rev int,
    created_at timestamp,
    updated_at timestamp,
    PRIMARY KEY (space_id, id)
);

-- Who answered. The counts share the partition with the answers so that both change in one
-- conditional batch, which is what keeps an event's capacity exact. remind_minutes is kept
-- only on the person's own instance.
CREATE TABLE IF NOT EXISTS space_event_rsvps (
    space_id bigint,
    event_id bigint,
    user_id bigint,
    status text,
    remind_minutes int,
    answered_at timestamp,
    going_count int static,
    interested_count int static,
    declined_count int static,
    rev int static,
    PRIMARY KEY ((space_id, event_id), user_id)
);

-- One person's answers, for their own list of events. space_event_rsvps is the truth.
CREATE TABLE IF NOT EXISTS space_event_rsvps_by_user (
    user_id bigint,
    space_id bigint,
    event_id bigint,
    PRIMARY KEY (user_id, space_id, event_id)
);

-- What an event has coming up (reminders, its end, its removal), by the UTC hour it falls in.
-- A row the event no longer agrees with is stale and is dropped when due.
CREATE TABLE IF NOT EXISTS space_event_queue (
    bucket text,
    at timestamp,
    space_id bigint,
    event_id bigint,
    kind text,
    PRIMARY KEY (bucket, at, space_id, event_id, kind)
);

-- The upcoming events on another instance's Discover card, as JSON.
ALTER TABLE discover_remote_listings ADD events text;
