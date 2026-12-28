# OAuth token rotation

Upgrading does not require a schema migration or a client change. Upgrade
every API replica together: older binaries do not enforce the grant pointer
and may still accept old tokens.

An access token lasts seven days. A refresh token is single-use and lasts
30 days from when that pair was issued. A successful exchange starts a new
30-day window; an application that has been inactive longer must ask the
user to authorize it again. The same rule uses the stored creation time on
pre-upgrade tokens. Existing older rows are not scanned or deleted at upgrade.

Only the pair named by the user's current application grant authorizes
requests. Replacing and revoking it use a Scylla conditional write. When two
refreshes overlap, one wins; the other receives `invalid_grant`. Clients
should serialize refreshes and persist the replacement pair before using it.
If the successful response is lost, the old token is not reusable, and the
user may need to authorize the application again.
