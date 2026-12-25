-- Daily totals about a bot, for its owner (issue #73): counts only, never who, where or what was
-- said. writer is the process that counted: each writes the total it has seen under its own name
-- and a read adds them up, so writing a total twice changes nothing. Gone after 91 days.
CREATE TABLE IF NOT EXISTS bot_stats (
    bot_id bigint,
    day date,
    kind text,
    name text,
    writer text,
    count bigint,
    PRIMARY KEY (bot_id, day, kind, name, writer)
) WITH CLUSTERING ORDER BY (day DESC) AND default_time_to_live = 7862400;
