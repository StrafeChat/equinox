-- Stage rooms (issue #75): a space voice room (type 4) where a few people speak and everyone
-- else listens. A flag on the voice room, as announcement is on a text room, so a client or an
-- instance that does not know stages still shows a voice room it may listen to: the media
-- server is what keeps the audience from speaking. Who is on stage lives with the voice states
-- in Redis and is never stored here.

ALTER TABLE rooms ADD stage boolean;
