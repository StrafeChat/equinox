-- Additive private-room membership token for conditional read-cursor writes.
-- Legacy rows retain null; each new flagged join gets a fresh UUID in its INSERT.
-- All private-room writers must upgrade together before enabling regional recovery.
ALTER TABLE rooms_by_user ADD read_membership_revision uuid;
