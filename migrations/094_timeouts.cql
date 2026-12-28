-- Members who may not post or join voice for a while (issue #86). Apart from the membership, so
-- that leaving and coming back does not end one. Each row is written with a TTL and goes by
-- itself. An instance with a copy of the space keeps its own people's; the origin has them all.
CREATE TABLE IF NOT EXISTS space_timeouts (
    space_id bigint,
    user_id bigint,
    until timestamp,
    by_id bigint,
    reason text,
    created_at timestamp,
    PRIMARY KEY (space_id, user_id)
);

-- When a space ban lifts itself. Null is a ban that stays until somebody lifts it.
ALTER TABLE space_bans ADD expires_at timestamp;
