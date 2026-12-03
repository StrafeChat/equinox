-- Single sign-on: which identity at the instance's OpenID Connect provider belongs to which
-- account (internal/modules/sso). Additive; nothing else reads these tables. Nothing from the
-- provider is kept beyond this pairing: no tokens, no groups, no profile.

-- One row per identity, claimed with IF NOT EXISTS so two accounts can never both hold it.
-- blocked is set when an administrator deletes a banned account: the identity stays claimed by
-- nobody, so the same person cannot come straight back through SSO.
CREATE TABLE IF NOT EXISTS sso_identities (
    issuer text,
    subject text,
    user_id bigint,
    linked_at timestamp,
    blocked boolean,
    PRIMARY KEY ((issuer, subject))
);

-- The account's side, for Settings and for releasing the identity when the account goes.
CREATE TABLE IF NOT EXISTS sso_identities_by_user (
    user_id bigint,
    issuer text,
    subject text,
    linked_at timestamp,
    PRIMARY KEY ((user_id), issuer, subject)
);
