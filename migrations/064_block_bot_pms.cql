-- An account's "Allow PMs from bots" setting, stored inverted so the null every existing row
-- reads as is the default (allowed). True refuses new PMs a bot starts with the account.
ALTER TABLE users ADD block_bot_pms boolean;
