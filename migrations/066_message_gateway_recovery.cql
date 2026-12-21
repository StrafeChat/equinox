-- Optional staging recovery marker; no message payload or additional identity data.
-- Written in the SAME statement as the message mutation. Default writers do not use it.
ALTER TABLE messages ADD gateway_dirty uuid;
