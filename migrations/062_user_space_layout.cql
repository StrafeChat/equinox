-- How a person has arranged their spaces list: the rail order (space and folder ids), the
-- order of their spaces, and their folders (name, colour, icon, member spaces). One row per
-- account, written whole by any of their clients and pushed to the others
-- (USER_SPACE_LAYOUT_UPDATE). Nothing in it is about anyone else; it goes with the account.
CREATE TABLE IF NOT EXISTS user_space_layout (
    user_id bigint PRIMARY KEY,
    layout text,
    updated_at timestamp
);
