package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// A snowflake id carries the node id of the process that made it, so two processes making
// ids at once must never share one. Each API process leases its node id in Redis
// (<prefix>cluster:snowflake:<n>) for as long as it runs: the configured SNOWFLAKE_NODE_ID
// when it is the only one, or any free id in SNOWFLAKE_NODE_RANGE when there are replicas.
// A second process configured with the same fixed id waits for it, then refuses to start,
// rather than make ids that may collide.
const (
	snowflakeLeaseTTL   = 30 * time.Second
	snowflakeRenewEvery = 10 * time.Second
)

// snowflakeWait is how long a starting process waits for a held id: a crashed predecessor's
// lease runs out within the TTL. A variable only so tests can shorten it.
var snowflakeWait = snowflakeLeaseTTL + 5*time.Second

// SnowflakeNodes is what the process may use: a fixed id, or a range [Lo, Hi].
type SnowflakeNodes struct {
	Fixed  int64
	Lo, Hi int64
	Ranged bool
}

// ParseSnowflakeRange reads SNOWFLAKE_NODE_RANGE ("lo-hi", both within 0-1023).
func ParseSnowflakeRange(raw string) (lo, hi int64, err error) {
	a, b, ok := cutDash(raw)
	if !ok {
		return 0, 0, errors.New("SNOWFLAKE_NODE_RANGE must look like 100-131")
	}
	lo, err1 := strconv.ParseInt(a, 10, 64)
	hi, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || lo < 0 || hi > 1023 || lo > hi {
		return 0, 0, errors.New("SNOWFLAKE_NODE_RANGE must be two ids within 0-1023, low first")
	}
	return lo, hi, nil
}

func cutDash(s string) (string, string, bool) {
	for i := 1; i < len(s); i++ {
		if s[i] == '-' {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

// KEYS: 1 lease. ARGV: 1 token, 2 ttl ms. 1 = renewed, -1 = no longer ours.
var snowflakeRenewScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur == ARGV[1] then redis.call('PEXPIRE', KEYS[1], ARGV[2]) return 1 end
return -1
`)

// Redis is the authoritative sequencer as well as the node registry. The clock key
// has no TTL: process restarts and lease handoffs must not reset a millisecond's sequence.
// Return components, never a 64-bit ID through Lua's floating point representation.
var snowflakeNextScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return redis.error_reply('snowflake ownership lost') end
local now = redis.call('TIME')
local ms = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
local clock = redis.call('HMGET', KEYS[2], 'ms', 'seq')
local last = tonumber(clock[1]) or 0
local seq = 0
if ms <= last then ms = last; seq = (tonumber(clock[2]) or 0) + 1 end
if seq > 4095 then ms = ms + 1; seq = 0 end
if ms < 1288834974657 or ms - 1288834974657 >= 2199023255552 then
 return redis.error_reply('snowflake timestamp out of range')
end
redis.call('HSET', KEYS[2], 'ms', ms, 'seq', seq)
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return {ms, seq}
`)

// ValidateSnowflakeRedis requires durable, non-evicting coordination. ID reservations
// cannot be discarded by memory pressure or an acknowledged-write loss on restart.
// Standalone Redis is supported; asynchronous replica failover is not an ID authority.
func ValidateSnowflakeRedis(ctx context.Context, rdb *redis.Client) error {
	values := map[string]string{}
	for _, setting := range []string{"maxmemory-policy", "appendonly", "appendfsync"} {
		value, err := rdb.ConfigGet(ctx, setting).Result()
		if err != nil {
			return fmt.Errorf("checking ID store durability: %w", err)
		}
		values[setting] = value[setting]
	}

	if values["maxmemory-policy"] != "noeviction" || values["appendonly"] != "yes" || values["appendfsync"] != "always" {
		return errors.New("ID allocation requires Redis maxmemory-policy=noeviction, appendonly=yes, appendfsync=always")
	}
	return nil
}

// InitSnowflake holds a node and installs a Redis-backed sequencer. Each ID is reserved
// atomically with ownership validation, so a paused or partitioned process cannot issue
// a duplicate after a takeover. Without Redis, only an explicitly fixed single process
// may use the local generator.
func InitSnowflake(ctx context.Context, rdb *redis.Client, prefix string, nodes SnowflakeNodes) (release func(), err error) {
	if rdb == nil {
		if nodes.Ranged {
			return nil, errors.New("SNOWFLAKE_NODE_RANGE needs Redis")
		}
		id.Init(nodes.Fixed)
		return func() {}, nil
	}
	if err := ValidateSnowflakeRedis(ctx, rdb); err != nil {
		return nil, err
	}
	candidates := []int64{nodes.Fixed}
	if nodes.Ranged {
		candidates = candidates[:0]
		n := nodes.Hi - nodes.Lo + 1
		start := rand.Int64N(n) // replicas starting together try different ids first
		for i := int64(0); i < n; i++ {
			candidates = append(candidates, nodes.Lo+(start+i)%n)
		}
	}
	host, _ := os.Hostname()
	tok := host + "/" + token()
	key := func(n int64) string { return prefix + "cluster:snowflake:" + strconv.FormatInt(n, 10) }

	deadline := time.Now().Add(snowflakeWait)
	waited := false
	for {
		for _, n := range candidates {
			ok, err := rdb.SetNX(ctx, key(n), tok, snowflakeLeaseTTL).Result()
			if err != nil {
				return nil, fmt.Errorf("leasing a snowflake node id: %w", err)
			}
			if !ok {
				continue
			}
			id.Init(n)
			clockKey := prefix + "cluster:snowflake-clock:" + strconv.FormatInt(n, 10)
			id.SetSource(func() (int64, error) {
				allocCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				parts, err := snowflakeNextScript.Run(allocCtx, rdb, []string{key(n), clockKey}, tok, snowflakeLeaseTTL.Milliseconds()).Int64Slice()
				if err != nil {
					return 0, err
				}
				if len(parts) != 2 {
					return 0, errors.New("invalid ID reservation reply")
				}
				return ((parts[0] - 1288834974657) << 22) | (n << 12) | parts[1], nil
			})
			logger.Info("cluster", "snowflake node id %d leased", n)
			renewCtx, stopRenew := context.WithCancel(ctx)
			keepSnowflake(renewCtx, rdb, key(n), tok, n)
			return func() {
				stopRenew()
				rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = leaseReleaseScript.Run(rctx, rdb, []string{key(n)}, tok).Err()
			}, nil
		}
		if time.Now().After(deadline) {
			if nodes.Ranged {
				return nil, fmt.Errorf("every snowflake node id in %d-%d is held by a running process: widen SNOWFLAKE_NODE_RANGE", nodes.Lo, nodes.Hi)
			}
			return nil, fmt.Errorf("SNOWFLAKE_NODE_ID %d is held by another running process; give each API replica its own with SNOWFLAKE_NODE_RANGE", nodes.Fixed)
		}
		if !waited {
			logger.Warn("cluster", "snowflake node id(s) in use; waiting up to %s for a previous process's lease to run out", snowflakeWait)
			waited = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// keepSnowflake renews the lease. Finding it taken by another process means this one
// stalled past the TTL and that process may be making ids with the same node id now: the
// only safe thing left is to stop, and be restarted with a free one.
func keepSnowflake(ctx context.Context, rdb *redis.Client, key, tok string, n int64) {
	safego.Go("cluster", func() {
		t := time.NewTicker(snowflakeRenewEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			res, err := snowflakeRenewScript.Run(rctx, rdb, []string{key}, tok, snowflakeLeaseTTL.Milliseconds()).Int()
			cancel()
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil:
				logger.Warn("cluster", "renewing snowflake node id %d: %v", n, err)
			case res < 0:
				logger.Error("cluster", "snowflake node id %d is now held by another process; stopping so ids cannot collide", n)
				os.Exit(1)
			}
		}
	})
}
