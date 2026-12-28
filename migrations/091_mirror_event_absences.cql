-- An origin can withdraw an event before any copy arrives. Keep the ordering
-- fence for the lifetime of the mirror, not merely for the relay retry TTL:
-- an in-flight relay or an old snapshot can still contain the event.
CREATE TABLE IF NOT EXISTS mirror_event_absences (
    space_id bigint,
    event_id bigint,
    revision_ms bigint,
    observed_at timestamp,
    terminal boolean,
    PRIMARY KEY (space_id, event_id)
);
