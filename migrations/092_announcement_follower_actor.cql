-- The authenticated follower's user id on the source instance (a shadow id for
-- a remote user). Existing local followers resolve their webhook creator; old
-- remote follows cannot prove an actor and must be unfollowed and followed again.
ALTER TABLE announcement_followers ADD actor_id bigint;
