-- Same-row pending gateway publication for private-room read cursor mutations.
-- Does not represent mention-counter or push-job completion.
ALTER TABLE rooms_by_user ADD read_gateway_dirty uuid;
