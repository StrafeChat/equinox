// Package cluster is what lets several API processes share one instance: a periodic job run
// by one of them per round (Claim), work one of them owns at a time (Lease), and a snowflake
// node id no two of them share (InitSnowflake). Everything lives in the instance's Redis,
// under its cache prefix. Without Redis each helper behaves as if this were the only process.
package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/redis/go-redis/v9"
)

// Claim reports whether this process should run the round of the named periodic job: the
// first process to ask in a round gets it, the rest skip it. every is the job's interval;
// the claim lapses a little before the next round, so a process that died mid-run never
// keeps the job from the others for more than one round. A configured Redis that cannot
// answer skips the round: a dependency outage must not run it on every replica. With
// no Redis client, the single-process helper runs every round.
func Claim(ctx context.Context, rdb *redis.Client, prefix, job string, every time.Duration) bool {
	if rdb == nil {
		return true
	}
	ttl := every * 9 / 10
	if ttl < time.Second {
		ttl = time.Second
	}
	ok, err := rdb.SetNX(ctx, prefix+"cluster:job:"+job, token(), ttl).Result()
	return err == nil && ok
}

// Lease is exclusive ownership of something, held by one process at a time and renewed
// while it works on it. The holder must renew more often than ttl; a lease it failed to
// renew may already be another process's.
type Lease struct {
	rdb   *redis.Client
	key   string
	ttl   time.Duration
	token string
}

// NewLease names a lease; nothing is taken until Acquire.
func NewLease(rdb *redis.Client, prefix, name string, ttl time.Duration) *Lease {
	return &Lease{rdb: rdb, key: prefix + "cluster:lease:" + name, ttl: ttl, token: token()}
}

// KEYS: 1 lease. ARGV: 1 token, 2 ttl ms. Takes a free lease or renews our own.
var leaseAcquireScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur == false or cur == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
end
return 0
`)

// KEYS: 1 lease. ARGV: 1 token. Frees the lease only if it is ours.
var leaseReleaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
`)

// Acquire takes the lease, or renews it when this process holds it already. Without Redis
// it always succeeds. An error leaves the caller to decide; it holds nothing it knows of.
func (l *Lease) Acquire(ctx context.Context) (bool, error) {
	if l == nil || l.rdb == nil {
		return true, nil
	}
	n, err := leaseAcquireScript.Run(ctx, l.rdb, []string{l.key}, l.token, l.ttl.Milliseconds()).Int()
	return n == 1, err
}

// Release gives the lease up if this process holds it.
func (l *Lease) Release(ctx context.Context) {
	if l == nil || l.rdb == nil {
		return
	}
	_ = leaseReleaseScript.Run(ctx, l.rdb, []string{l.key}, l.token).Err()
}

func token() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
