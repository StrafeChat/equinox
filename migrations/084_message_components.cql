-- Buttons and select menus on a bot's message (messages/components.go), stored as JSON.
ALTER TABLE messages ADD components text;

-- The message a pressed button, a used menu or a sent form belongs to, for the bot's answer.
ALTER TABLE interactions ADD source_id bigint;
ALTER TABLE interactions ADD source_ephemeral boolean;

-- The key this instance seals private answers' buttons and open forms with
-- (commands/seal.go): one row, made on first use, the same for every replica and region.
CREATE TABLE IF NOT EXISTS interaction_keys (
    id tinyint PRIMARY KEY,
    key blob
);
