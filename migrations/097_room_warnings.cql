-- Rooms and spaces for adults only, and spoiler rooms (issue #90). On a space age_restricted covers
-- every room. Null is false.
ALTER TABLE rooms ADD age_restricted boolean;
ALTER TABLE rooms ADD spoiler boolean;
ALTER TABLE spaces ADD age_restricted boolean;
