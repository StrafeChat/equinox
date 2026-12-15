#!/usr/bin/env bash
# Two-instance federation privacy test: builds equinox, migrates two brand-new keyspaces,
# starts instance A (a.test) and instance B (b.test) - each its own API + stargate gateway,
# keyspace, Redis, Ed25519 key and snowflake node - with a recording proxy in front of each
# one's federation endpoint, then runs privacy.mjs against them.
#
# Meant for CI (.github/workflows/federation-e2e.yml) against disposable Scylla, Redis and
# LiveKit containers. It creates its keyspaces with `cmd/migrate -create-keyspace` and
# refuses to run unless FED_E2E_DISPOSABLE=1 and - when FED_E2E_CQLSH can ask Scylla - the
# keyspaces do not exist yet. It never adopts or re-migrates an existing keyspace.
#
# Environment (defaults in brackets):
#   FED_E2E_DISPOSABLE=1         required: the Scylla/Redis below are throwaway
#   SCYLLA_HOSTS [127.0.0.1]     SCYLLA_PORT [9042]
#   FED_E2E_KEYSPACE_A [fede2e_a]  FED_E2E_KEYSPACE_B [fede2e_b]
#   REDIS_A_ADDR [127.0.0.1:6391]  REDIS_B_ADDR [127.0.0.1:6392]   (one Redis each: pub/sub
#                                  channels are server-wide, not per database)
#   LIVEKIT_URL / LIVEKIT_API_KEY / LIVEKIT_API_SECRET   voice (both instances share one SFU)
#   FED_E2E_CQLSH                a cqlsh command prefix, e.g. "docker exec fed-scylla cqlsh":
#                                lets the test read B's tables directly
#   FED_E2E_WORK [./e2e-work]    logs, keys, binaries and proxy captures
set -euo pipefail

if [ "${FED_E2E_DISPOSABLE:-}" != 1 ]; then
  echo "refusing: set FED_E2E_DISPOSABLE=1 to confirm the Scylla/Redis given are disposable" >&2
  exit 2
fi

HERE=$(cd "$(dirname "$0")" && pwd)
EQ=$(cd "$HERE/../.." && pwd)
WORK=${FED_E2E_WORK:-$EQ/e2e-work}
mkdir -p "$WORK/bin"
WORK=$(cd "$WORK" && pwd)

SCYLLA_HOSTS=${SCYLLA_HOSTS:-127.0.0.1}
SCYLLA_PORT=${SCYLLA_PORT:-9042}
KS_A=${FED_E2E_KEYSPACE_A:-fede2e_a}
KS_B=${FED_E2E_KEYSPACE_B:-fede2e_b}
REDIS_A_ADDR=${REDIS_A_ADDR:-127.0.0.1:6391}
REDIS_B_ADDR=${REDIS_B_ADDR:-127.0.0.1:6392}

case "$KS_A$KS_B" in *fede2e*) ;; *) echo "keyspaces must be throwaway fede2e_* names" >&2; exit 2 ;; esac
for ks in "$KS_A" "$KS_B"; do
  case "$ks" in fede2e_*) ;; *) echo "keyspace $ks is not a throwaway fede2e_* name" >&2; exit 2 ;; esac
  if [ -n "${FED_E2E_CQLSH:-}" ]; then
    # shellcheck disable=SC2086
    if $FED_E2E_CQLSH -e "DESCRIBE KEYSPACE $ks" >/dev/null 2>&1; then
      echo "keyspace $ks already exists; refusing (this test only ever creates fresh keyspaces)" >&2
      exit 2
    fi
  fi
done

echo "== build"
(cd "$EQ" && go build -o "$WORK/bin/api" ./cmd/api && go build -o "$WORK/bin/stargate" ./cmd/stargate && go build -o "$WORK/bin/migrate" ./cmd/migrate)

echo "== migrate fresh keyspaces"
for ks in "$KS_A" "$KS_B"; do
  (cd "$EQ" && ENV_FILE=/nonexistent TOTP_ENCRYPTION_KEY=0000000000000000000000000000000000000000000000000000000000000000 "$WORK/bin/migrate" -create-keyspace -keyspace "$ks" -hosts "$SCYLLA_HOSTS" -port "$SCYLLA_PORT" -dir ./migrations) > "$WORK/migrate-$ks.log" 2>&1 || { cat "$WORK/migrate-$ks.log"; exit 1; }
  tail -n 2 "$WORK/migrate-$ks.log"
done

PIDS=()
cleanup() {
  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
}
trap cleanup EXIT

: > "$WORK/proxy-a.jsonl"
: > "$WORK/proxy-b.jsonl"
# proxy :4890 fronts A's API (B -> A traffic), proxy :4891 fronts B's (A -> B traffic).
node "$HERE/proxy.mjs" 4890 http://127.0.0.1:4800 "$WORK/proxy-a.jsonl" > "$WORK/proxy-a.log" 2>&1 & PIDS+=($!)
node "$HERE/proxy.mjs" 4891 http://127.0.0.1:4810 "$WORK/proxy-b.jsonl" > "$WORK/proxy-b.log" 2>&1 & PIDS+=($!)

common_env() {
  echo ENV_FILE=/nonexistent LOG_LEVEL=${FED_E2E_LOG_LEVEL:-info} \
    CAPTCHA=false INVITE_ONLY=false EMAIL_VERIFICATION=false EMAIL_BLOCK_DISPOSABLE=false PM_POLICY=open \
    TOTP_ENCRYPTION_KEY=0000000000000000000000000000000000000000000000000000000000000000 \
    SCYLLA_HOSTS="$SCYLLA_HOSTS" SCYLLA_PORT="$SCYLLA_PORT" \
    STARGATE_ALLOWED_ORIGINS=http://localhost:3000 FEDERATION_ALLOW_INSECURE=true \
    LIVEKIT_URL="${LIVEKIT_URL:-}" LIVEKIT_API_KEY="${LIVEKIT_API_KEY:-}" LIVEKIT_API_SECRET="${LIVEKIT_API_SECRET:-}"
}

start_instance() { # name port gwport keyspace redis node domain proxyport peerdomain peerproxyport
  local name=$1 port=$2 gw=$3 ks=$4 redis=$5 node=$6 domain=$7 pport=$8 peer=$9 peerport=${10}
  local envs
  envs="$(common_env) PORT=$port STARGATE_PORT=$gw SCYLLA_KEYSPACE=$ks REDIS_ADDR=$redis REDIS_DB=0 \
    REDIS_CACHE_PREFIX=fede2e$name: SNOWFLAKE_NODE_ID=$node FEDERATION_DOMAIN=$domain \
    FEDERATION_PUBLIC_URL=http://127.0.0.1:$pport FEDERATION_GATEWAY_URL=ws://127.0.0.1:$gw/events \
    FEDERATION_STATIC_PEERS=$peer=http://127.0.0.1:$peerport FEDERATION_KEY_FILE=$WORK/federation-$name.key"
  # The API creates the federation key on first start; the gateway reads the same file, so
  # it starts once the API answers.
  (cd "$WORK" && exec env $envs "$WORK/bin/api" > "$WORK/$name-api.log" 2>&1) & PIDS+=($!)
  wait_up "$name" "$port"
  (cd "$WORK" && exec env $envs "$WORK/bin/stargate" > "$WORK/$name-stargate.log" 2>&1) & PIDS+=($!)
  wait_up "$name" "$gw"
}

up() { curl -s -o /dev/null -w '%{http_code}' "$1" 2>/dev/null | grep -q -E '^[1-5]'; }
wait_up() { # name port
  for i in $(seq 1 90); do
    if up "http://127.0.0.1:$2/"; then return 0; fi
    sleep 1
  done
  echo "$1 :$2 did not come up" >&2
  tail -n 60 "$WORK/$1-api.log" "$WORK/$1-stargate.log" >&2 || true
  exit 1
}

echo "== start a.test and b.test"
wait_up a 4890
wait_up b 4891
start_instance a 4800 4801 "$KS_A" "$REDIS_A_ADDR" 101 a.test 4890 b.test 4891
start_instance b 4810 4811 "$KS_B" "$REDIS_B_ADDR" 102 b.test 4891 a.test 4890
for d in a:4890 b:4891; do
  curl -sf "http://127.0.0.1:${d#*:}/.well-known/strafe" > /dev/null || { echo "${d%%:*}: no /.well-known/strafe through the proxy" >&2; exit 1; }
done
echo "both instances up"

echo "== privacy test"
set +e
FED_E2E_WORK="$WORK" node "$HERE/privacy.mjs"
status=$?
set -e
exit $status
