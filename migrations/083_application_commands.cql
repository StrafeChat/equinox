-- Commands an application declares. `definition` is its JSON (description, options, default
-- permissions); type and name are what must be unique together.
CREATE TABLE IF NOT EXISTS application_commands (
    application_id bigint,
    id bigint,
    type tinyint,
    name text,
    definition text,
    version bigint,
    created_at timestamp,
    updated_at timestamp,
    PRIMARY KEY (application_id, id)
);

-- One use of a command, kept as long as the bot may answer it. Who and where, never what was
-- typed: the options go to the bot and nowhere else.
CREATE TABLE IF NOT EXISTS interactions (
    id bigint PRIMARY KEY,
    kind tinyint,
    bot_id bigint,
    user_id bigint,
    room_id bigint,
    command_type tinyint,
    command_name text,
    peer text,
    peer_id bigint,
    ticket text,
    state tinyint,
    ephemeral boolean,
    message_id bigint,
    created_at timestamp
) WITH default_time_to_live = 960;

-- Who may use a bot's commands in a space, and where (spaces/command_settings.go).
CREATE TABLE IF NOT EXISTS space_command_settings (
    space_id bigint,
    bot_id bigint,
    settings text,
    PRIMARY KEY (space_id, bot_id)
);

-- {"id","type","name","user_id"} on a bot's answer to a command.
ALTER TABLE messages ADD interaction text;
