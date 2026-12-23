-- Ignored users: a one-directional set on the ignorer's own row, the same shape as `blocks`.
-- Private to its owner: an ignore collapses the person's messages in shared rooms and keeps
-- them from notifying or badging, and nothing tells them - or their instance - about it.
ALTER TABLE users ADD ignores set<bigint>;
