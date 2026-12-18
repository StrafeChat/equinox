-- Staging-only optimistic concurrency for room preview projection. No content copy.
-- All writers must enable REGIONAL_ROOM_PREVIEW_RECOVERY together after applying this.
ALTER TABLE rooms ADD last_message_revision uuid;
