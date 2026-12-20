-- Durable regional storage for single-use auth/security state: SSO OIDC state,
-- tickets and step-up tokens; MFA pending logins, attempt counters, TOTP replay
-- guards and WebAuthn ceremonies; Altcha captcha replay guards; and email
-- verification/reset tokens and cooldowns.
-- Opt-in via REGIONAL_SCYLLA_AUTH_STATE=true; defaults remain the existing Redis keys.
CREATE TABLE IF NOT EXISTS auth_ephemeral_state (
    namespace text,
    key text,
    value blob,
    count bigint,
    expires_at timestamp,
    PRIMARY KEY ((namespace, key))
);
