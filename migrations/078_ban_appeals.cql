-- Ban appeals: one per ban, so it lives on the ban's own row and goes when the ban does
-- (revoked, or the space deleted). appeal_status is empty (none), "open" or "denied"; an
-- accepted appeal is a revoked ban, which has no row.
ALTER TABLE space_bans ADD appeal_text text;
ALTER TABLE space_bans ADD appeal_status text;
ALTER TABLE space_bans ADD appeal_at timestamp;
ALTER TABLE space_bans ADD appeal_decided_by bigint;
ALTER TABLE space_bans ADD appeal_decided_at timestamp;
