-- Recent activity: the games an account played in the last 14 days, for its profile. Kept
-- only for accounts that turned it on (user_recent_activity_settings), written by the
-- gateway while the account shares what it plays and is not invisible, and nothing older
-- than 14 days survives: every write carries a 14-day TTL, so a game drops off two weeks
-- after it was last seen. Turning it off deletes the account's rows. One row per game,
-- keyed by the name the desktop reported; started_at is the last session's start and
-- last_played_at when it was last seen running (both unix ms).
CREATE TABLE IF NOT EXISTS user_recent_activity (
    user_id bigint,
    name text,
    started_at bigint,
    last_played_at bigint,
    PRIMARY KEY (user_id, name)
) WITH default_time_to_live = 1209600;

-- Whether an account keeps recent activity at all. No row is off.
CREATE TABLE IF NOT EXISTS user_recent_activity_settings (
    user_id bigint PRIMARY KEY,
    enabled boolean,
    updated_at timestamp
);
