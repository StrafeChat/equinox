-- Vanity invite links for official spaces: one row per claimed code, pointing at the space
-- that owns it. The space row also carries vanity_url_code for display and federation; this
-- table is the unique lookup that turns /invite/<code> into a join.
CREATE TABLE IF NOT EXISTS space_vanity_by_code (
    code text PRIMARY KEY,
    space_id bigint,
    created_at timestamp
);
