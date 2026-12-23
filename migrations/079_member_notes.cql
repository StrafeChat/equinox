-- Moderators' private notes on a person in a space, kept at the space's origin. They outlast
-- the membership (that is what they are for) but not the account or the space.
CREATE TABLE IF NOT EXISTS space_member_notes (
    space_id bigint,
    user_id bigint,
    id bigint,
    author_id bigint,
    note text,
    created_at timestamp,
    PRIMARY KEY (space_id, user_id, id)
);

-- Which spaces may hold notes on an account, so that deleting the account finds them. A row
-- can outlive the last note; it only names a place to look.
CREATE TABLE IF NOT EXISTS space_member_notes_by_user (
    user_id bigint,
    space_id bigint,
    PRIMARY KEY (user_id, space_id)
);
