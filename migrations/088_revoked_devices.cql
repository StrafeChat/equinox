-- Removing an encryption device has to last (issue #128). It used to delete the device's keys and
-- nothing else, and the device, still signed in, published them again within a minute.
--
-- revoked_devices remembers what was removed, so the same id cannot come back with a sign-in from
-- before that. revoked_by is the session that removed it: a browser retiring its own old device
-- is not signed out for it.
CREATE TABLE IF NOT EXISTS revoked_devices (
    user_id bigint,
    device_id bigint,
    revoked_at timestamp,
    revoked_by bigint,
    PRIMARY KEY (user_id, device_id)
);

-- The session that last used a device, which is the one to end when the device is removed. Null
-- for a device not used since this was added, and for a bot's.
ALTER TABLE device_keys ADD session_id bigint;
