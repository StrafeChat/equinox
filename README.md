# equinox

The backend of [Strafe](https://github.com/StrafeChat), written in Go with
[Fiber](https://gofiber.io). Every Strafe instance runs it: accounts, spaces, rooms, messages,
permissions, moderation, federation with other instances, and the realtime gateway the apps
connect to.

Part of [StrafeChat](https://github.com/StrafeChat). It is deployed for you by
[`StrafeChat/deploy`](https://github.com/StrafeChat/deploy); you only need what follows if you
are working on equinox itself.

## What is in it

Four programs share this module:

| Command | What it does |
| --- | --- |
| `cmd/api` | The REST API (port 4000). |
| `cmd/stargate` | The WebSocket gateway that pushes events to clients (port 4001). It shares ScyllaDB and Redis with the API. |
| `cmd/migrate` | Applies the CQL schema migrations. |
| `cmd/pushgateway` | An optional relay from Web Push to Apple and Google, for the official mobile apps. It cannot read what it relays. |

Features live in `internal/modules/<area>`: auth, users, spaces, rooms, messages,
permissions, voice (on LiveKit), devices (end-to-end encryption keys), webhooks, OAuth2
applications and bots, instance administration and more. Federation is in
`internal/federation`, the gateway in `internal/stargate`.

For voice bots, see [voice state events and room entry identity](#voice-state-events).

A few things hold everywhere:

- **The server cannot read encrypted rooms.** Private messages are end-to-end encrypted by
  default and space rooms can opt in. For those rooms equinox stores and relays ciphertext,
  and moves the devices' keys without ever holding them.
- **Instances federate.** Each has its own domain and Ed25519 key, and talks to others over
  signed HTTP. A space can live on one instance and be joined from another. The protocol is in
  [deploy/docs/FEDERATION.md](https://github.com/StrafeChat/deploy/blob/main/docs/FEDERATION.md).
- **Configuration comes from the environment.** See [`.env.example`](.env.example).

## Running it

You need Go (the version in `go.mod`), ScyllaDB and Redis. Files such as avatars and uploads go
to [nebula](https://github.com/StrafeChat/nebula), and calls to a LiveKit server; both are
optional for working on the rest.

```bash
cp .env.example .env              # set SCYLLA_HOSTS, SCYLLA_KEYSPACE and REDIS_ADDR
go run ./cmd/migrate -create-keyspace
go run ./cmd/api
go run ./cmd/stargate             # in another terminal
go test ./...
```

The [web client](https://github.com/StrafeChat/web.strafe.chat) talks to `localhost:4000` and
`localhost:4001` by default.

## Database migrations

Schema changes live in `migrations/*.cql` and are applied, in file order, by the
`migrate` command. It records what it ran in a `schema_migrations` table so it is safe
to run repeatedly. A keyspace that already has tables but no `schema_migrations` (one
migrated by hand with `cqlsh`) is refused: some files are destructive (`019` drops and
recreates `device_keys`), so replaying them would wipe data. Adopt such a keyspace once
with `-adopt`, which records every current file as applied without executing anything.

```bash
go run ./cmd/migrate -dry-run          # list pending migrations
go run ./cmd/migrate                   # apply them to SCYLLA_KEYSPACE from .env
go run ./cmd/migrate -adopt            # hand-migrated keyspace: record files as applied, once
go run ./cmd/migrate -create-keyspace  # also create the keyspace on a fresh cluster
ENV_FILE=.env.other go run ./cmd/migrate
```

The Docker deployment in `deploy/` runs the same command before starting the API.

### Announcement follows (migration 092)

Run the additive migration before upgrading the API. New follows record who followed on
the source instance. A local follow made before the upgrade uses the creator of its
webhook. Old remote follows have no recorded creator: their target administrator must
unfollow and follow again to receive new publications. Deletes still clean up existing
copies. Upgrade all API replicas before relying on the new checks, including outbox retries.

## Build identity and Redis requirements

The component version is committed in `internal/buildinfo/VERSION`. API discovery reports
that version and a Git revision (with `+dirty` for local modifications). Container source
archives can pass `--build-arg VCS_REF=<full-commit>`; Git contexts retain their metadata in
build stages. An unknown revision is not acceptable for a release artifact.

API IDs are reserved in Redis with node ownership and a persistent per-node clock. Redis
must use `maxmemory-policy noeviction`, `appendonly yes` and `appendfsync always`; startup
checks these settings. Each ID requires a round trip and durable write. Redis failure
refuses new IDs; there is no local fallback. Standalone durable Redis is supported;
asynchronous replica failover is not an ID authority. Never clear the clock keys while
writers are live, and include Redis in consistent backup/restore procedures.

Permission snapshots are read from Scylla per operation. Upgrade every API and Stargate
process together: older nodes retain the permission cache race. See the deploy repository's
release progress and upgrade notes before upgrading.

## Federation discovery

If the client API runs on a parent of `FEDERATION_DOMAIN` (for example,
`FEDERATION_PUBLIC_URL=https://example.org/api` and `FEDERATION_DOMAIN=app.example.org`),
serve `/.well-known/strafe` and proxy `/api/federation/v1/*` directly on
`app.example.org` without redirects. Omit `/api` from the proxy path if the
public URL has no path. Equinox advertises the identity host for signed requests
and keeps the parent URL for clients. Development instances with
`FEDERATION_ALLOW_INSECURE=true` retain the configured API address.

## Federation request limits

The API allows 1,200 requests per minute per address under `/federation/v1` (IPv6
addresses share a /64). After signature and replay checks, each peer has separate
limits per route, shared by replicas using the same Redis store. On HTTP 429, wait
for the number of seconds in `Retry-After`.

| Read operation | Requests per minute per peer per route |
| --- | ---: |
| Directory | 60 |
| Space sync, message search | 120 |
| Profile by name or id, invite preview, member page, message history, individual message, pin list | 600 |

Signed control requests over 4 MiB return HTTP 413. The limit applies to both
the uploaded bytes and the decoded body. Room and space message relays,
announcement delivery and to-device messages retain their existing limits.

Each discovery client allows up to 32 concurrent fetches. Lookups for the same
domain share a fetch. It caches up to 512 successful documents for an hour, with
separate limits of 1,024 entries each for failed lookups and forced refreshes.
Both use a one-minute cooldown. A full cache evicts the oldest entry first.

### Device key exchange

Local and federated key requests also share a Redis budget for each requester and
target account at the target's home instance: 12 device-list lookups and 32 claim
units per minute, with separate fixed windows. A claim costs one unit per device.
A single request for more than 32 distinct devices can still bootstrap all of
them at once, but only in a fresh window; it spends the whole allowance.
A batch cannot claim two keys for the same device under different ID spellings.
User ID aliases share the same budget; the limits do not combine a room's
different members or apply to one's own devices. This is
in addition to, not a replacement for, the relationship and route checks.

When a pair is rate limited the key endpoint returns 429 with `Retry-After`.
An unavailable budget store returns
503 before any local or remote claim is attempted. If a contacted instance replies
429, a client working with several instances gets the remaining results plus
`M_LIMIT_EXCEEDED` for that domain in `failures`, not an empty device list.

## Gateway event-stream recovery

Stargate accepts `/events` connections only after Redis confirms its event subscription.
`GET /readyz` returns 204 while that subscription is confirmed, otherwise 503. This is an
**event-stream readiness signal only**: it does not certify Scylla, node-registry ownership,
voice or whole-region availability. It is not wired to production ingress by this change.

An observed Pub/Sub disconnect, read timeout or re-subscription closes existing sockets.
Authentication started before the gap cannot register after recovery. Clients reconnect,
authenticate against Scylla (without the session cache) and obtain a new READY/subscriptions.
Idle streams are pinged every three seconds; a stalled read times out after ten seconds.
Detection is not instantaneous and is subject to process scheduling and network timeouts.
The receiver uses the low-level receive API so a client-library reconnect or an overflowing
application channel cannot silently conceal a stream gap.

[Redis Pub/Sub](https://redis.io/docs/latest/develop/pubsub/) has at-most-once delivery.
This fence does not add durable publication/replay, recover every missed event, guarantee
an atomic snapshot/subscribe boundary, or detect a mutation whose publish never succeeded.
The API session cache, node registry, IDs, jobs and other Redis authorities still require
regional work. Do not deploy independent regional Redis servers on the strength of this change.

Run the real-disconnect regression against a disposable Redis (the test kills only its
uniquely named Pub/Sub connection):

```sh
STARGATE_TEST_REDIS=redis://127.0.0.1:6379/2 go test -race ./internal/stargate -run TestEventStream -count=1 -v
```

## Voice state events

`VOICE_STATE_UPDATE` still carries the full state of one user. Only a **non-leaving**
event with `reason: "joined"` or `reason: "moved"` is an arrival in `room_id`.
A member entering a lobby, including a deliberate re-entry, can trigger a bot;
occupancy observed in READY, REST, or a mirrored snapshot cannot.

| reason | Meaning |
| --- | --- |
| `joined` | Entered this room. This can also be the visible side of a move from a hidden room. |
| `moved` | Move between rooms: `left: true` on departure; absent on arrival. |
| `left` | Left this room; nothing about a destination is implied. |
| `updated` | Same room occupancy. `changed_fields` lists actual changes, e.g. `self_mute`, `self_deaf`, `mute`, `deaf`, `self_video`, `self_stream`, `connected`, or `session_id`. No arrival is implied by media connecting or a token refresh. |
| `synced` | The state was learned from a snapshot, token reply, or an older peer without event metadata. |

On a move the old room may see `moved_to`, and the destination may see
`previous_room_id`. A broadcast never names a room its audience may not view;
peers use room references rather than another instance's local IDs. Do not rely
on receiving both halves of a move or on their ordering across subscriptions.

For idempotent entry actions, key by `(user_id, room_id, joined_at)`, retaining
the full timestamp string. It stays fixed for self-state updates, moderation
flags, token refresh and media connection; a move starts a new room entry, even
on a move back to the same room. `session_id` identifies media credentials, not
room entry. Older gateways may omit `reason`; a consumer must not interpret a
missing reason, a cold cache or a changed session as a join.

## Session authority and missed revocations

The token table and Redis session cache are locators, not authorization authority. Every
lookup validates the canonical `sessions_by_user` row in Scylla, including identity and
token hash. Canonical read errors fail closed. Upgrade all backend processes together;
older processes can still authorize from stale indexes or caches.

Established gateway connections revalidate credentials without relying on a notification.
The first check is spread over 15–30 seconds; later checks wait 30 seconds after completion,
with five-second query timeouts. Invalid credentials or failed checks close that socket.
This adds database reads per live connection and one canonical read per API session-cache
hit; regional load and WAN behavior still need benchmarking before production rollout.
This is account-access reconciliation, not room-event replay or instantaneous revocation.
See [regional delivery preparation](https://github.com/StrafeChat/deploy/blob/main/regions/EVENT_DELIVERY.md).

## Contributing

Work happens on the `dev` branch. Read [AGENTS.md](AGENTS.md) first: it covers the project's
principles, its vocabulary (a server is a **Space**, a channel a **Room**, a DM a **PM**) and
how modules, permissions, the audit log and gateway events are meant to be extended.

## Licence

AGPL-3.0. See [LICENSE](LICENSE).

`INSTANCE_NAME` optionally sets the public name used by the official account and email.
It does not change the federation domain, account ids or encryption identities. Existing
official accounts adopt the configured name on startup.

For a prepared multi-datacenter deployment, `SCYLLA_LOCAL_DC` pins API/gateway query
coordinators to the exact DC reported by Scylla. An unavailable or misspelled local DC
refuses connection. Empty keeps the existing single-host routing. This does not create
replicas or lower QUORUM/SERIAL consistency; coordinate replication, readiness and failover
through the deploy repository's regional preparation guide before enabling it.

## Staging room-access reconciliation

`STARGATE_RECHECK_ROOMS=true` opts Stargate into checking every held room/space subscription
alongside its periodic credential check. The default is **false** until database load,
large accounts and WAN behavior are benchmarked. No production setting is changed here.
Checks reuse the existing subscription authorizer and room-permission rule, including PMs,
Section inheritance and private threads. A denied or inconclusive pass closes only that
socket, requiring fresh authentication and READY. A newer server grant or an unsubscribe
that overtakes a read is respected.

One five-second deadline covers credential validation, room checks and waiting for read
capacity. At most four room checks run per socket and 32 across one gateway process;
multiple gateways multiply that budget. The first pass is spread over 15–30 seconds and
later passes wait 30 seconds after completion. This is periodic reconciliation, not instant
revocation, atomic snapshots or event replay. Overload/timeouts close sockets and may cause
reconnect churn; do not enable it for production before capacity testing and batching work.

The shared permission snapshot also refuses failed or missing thread-parent reads, so an
unknown inheritance chain cannot lose a Section deny and become permissive. This resolver
fix is always active, independently of the staging switch.

READY assembly also closes and releases its connection on an authority read error, instead
of reporting an empty account as a successful READY. A retry can rebuild current state.

### Federated presence privacy

A shared Space permits ordinary presence (status and custom status), not games or
listening metadata. An instance receives activity only if at least one of its people
is the local account's current friend or shares a PM/group PM with them, and neither
person blocks the other. The decision uses current relationship and room membership
reads, not cached user profiles; queued activity is checked again before delivery.
Losing the last connection clears the previously relayed activity, with an offline
clear if the instance has no remaining Space or personal connection. Presence relays
are best-effort; already delivered data cannot be recalled from another instance,
and entries on peers that miss a clear expire under the existing activity TTL.
