-- What a public bot shows before it is added (issue #72). disclosure is what its developer says
-- it does with what it sees, as JSON; asks_changed_at is when that, or the permissions it asks
-- for, last changed.
ALTER TABLE applications ADD disclosure text;
ALTER TABLE applications ADD asks_changed_at timestamp;
-- The same facts about the bots other instances list, as JSON.
ALTER TABLE discover_remote_bots ADD about text;

-- What the people running a space approved for each bot in it, kept by the space's origin: a bot
-- that asks for more later is shown as doing so. asked is what it asked for then.
CREATE TABLE IF NOT EXISTS space_bot_installs (
    space_id bigint,
    bot_id bigint,
    approved_by bigint,
    approved_at timestamp,
    asked bigint,
    PRIMARY KEY (space_id, bot_id)
);

-- Members' reports of a bot, for the people running the space. One per member and bot; gone when
-- they are dealt with, or the bot is.
CREATE TABLE IF NOT EXISTS space_bot_reports (
    space_id bigint,
    bot_id bigint,
    reporter_id bigint,
    reason text,
    details text,
    created_at timestamp,
    PRIMARY KEY (space_id, bot_id, reporter_id)
);

-- A report about a bot of this instance that another instance passed on; it does not say whose
-- it was, so reporter_id is 0.
ALTER TABLE reports ADD from_domain text;
ALTER TABLE reports_by_status ADD from_domain text;
