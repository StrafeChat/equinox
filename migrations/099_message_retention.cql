-- Messages that are deleted by themselves once they are old enough (issue #92). On a space
-- retention_days is what its rooms follow, 0 or null keeping everything; on a room 0 or null follows
-- the space and -1 keeps everything. retention_at is when that was last changed.
ALTER TABLE spaces ADD retention_days int;
ALTER TABLE spaces ADD retention_at timestamp;
ALTER TABLE rooms ADD retention_days int;
ALTER TABLE rooms ADD retention_at timestamp;

-- The spaces with such a rule anywhere in them, for the job that deletes: always bucket 0.
CREATE TABLE IF NOT EXISTS retention_spaces (
    bucket int,
    space_id bigint,
    PRIMARY KEY (bucket, space_id)
);

-- How far that job got in a room: every message up to done_id is gone, but for those in kept, which
-- were pinned.
CREATE TABLE IF NOT EXISTS retention_progress (
    space_id bigint,
    room_id bigint,
    done_id bigint,
    kept set<bigint>,
    PRIMARY KEY (space_id, room_id)
);
