-- A space's own automod rules on words and links (issue #87), all in one row so that they change
-- as one. Kept only at the space's origin, and shown only to those who manage the space.
CREATE TABLE IF NOT EXISTS space_automod (
    space_id bigint PRIMARY KEY,
    rev bigint,
    rules text
);

-- The rev the rules had when they last changed; null for a space that never had any. Read with
-- the space on every message, so that the rules themselves are read only when they changed.
ALTER TABLE spaces ADD automod_rules_rev bigint;
