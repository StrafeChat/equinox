// Package cluster is what lets several API processes share one instance: a periodic job run
// by one of them per round (Claim), work one of them owns at a time (Lease), and a snowflake
// node id no two of them share (InitSnowflake). Everything lives in the instance's Redis,
// under its cache prefix. Without Redis each helper behaves as if this were the only process.
package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/scylladb/gocqlx/v3"
)

// Claim reports whether this process should run the round of the named periodic job: the
// first process to ask in a round gets it, the rest skip it. every is the job's interval;
// the claim lapses a little before the next round, so a process that died mid-run never
// keeps the job from the others for more than one round. A configured Redis or Scylla
// authority that cannot answer skips the round: a dependency outage must not run it on
// every replica. With no Redis or Scylla authority, the single-process helper runs every round.
func Claim(ctx context.Context, rdb *redis.Client, prefix, job string, every time.Duration) bool {
	if s := scyllaLeaseSession.Load(); s != nil {
		return scyllaClaim(ctx, *s, "job:"+job, every, func() time.Time { return time.Now().UTC() })
	}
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
//
// Redis can only say who holds the lease at the moment it answers. A process that stalls
// (a GC pause, a hung network, SIGSTOP) can resume believing it still holds a lease that
// expired and went to someone else meanwhile, so work that must not overlap checks two
// things: Renew, which succeeds only if the lease stayed ours without a gap, and HeldUntil,
// the local clock's conservative bound on when Redis will let it go.
type Lease struct {
	rdb    *redis.Client
	scylla *gocqlx.Session
	key    string
	ttl    time.Duration
	token  string
	now    func() time.Time

	mu         sync.Mutex
	generation int64
	until      time.Time // zero unless the last Acquire or Renew succeeded
}

// NewLease names a lease; nothing is taken until Acquire.
func NewLease(rdb *redis.Client, prefix, name string, ttl time.Duration) *Lease {
	if s := scyllaLeaseSession.Load(); s != nil {
		return NewScyllaLease(*s, name, ttl)
	}
	return &Lease{rdb: rdb, key: prefix + "cluster:lease:" + name, ttl: ttl, token: token()}
}

// Generation returns the strictly monotonic fencing generation for a Scylla-backed lease
// (0 for Redis/single-process leases).
func (l *Lease) Generation() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.generation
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

// KEYS: 1 lease. ARGV: 1 token, 2 ttl ms. Extends the lease only while it is still ours: one
// that lapsed, even if nobody took it since, is not renewed, so a holder can tell its
// ownership was continuous.
var leaseRenewScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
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
	if l != nil && l.scylla != nil {
		return l.acquireScylla(ctx)
	}
	return l.run(ctx, leaseAcquireScript)
}

// Renew extends a lease this process has held without interruption since its last Acquire
// or Renew. It fails when the lease lapsed in between, even if it is free again: whatever
// the holder learned while it held the lease may be stale by now, and it must start over
// from Acquire. Without Redis it always succeeds.
func (l *Lease) Renew(ctx context.Context) (bool, error) {
	if l != nil && l.scylla != nil {
		return l.renewScylla(ctx)
	}
	return l.run(ctx, leaseRenewScript)
}

func (l *Lease) run(ctx context.Context, script *redis.Script) (bool, error) {
	if l == nil {
		return true, nil
	}
	// Measured from before the request: Redis starts the ttl when it runs the script, which
	// is no earlier than this, so the bound errs towards letting go too soon.
	start := time.Now()
	ok, err := true, error(nil)
	if l.rdb != nil {
		var n int
		n, err = script.Run(ctx, l.rdb, []string{l.key}, l.token, l.ttl.Milliseconds()).Int()
		ok = err == nil && n == 1
	}
	l.mu.Lock()
	if ok {
		l.until = start.Add(l.ttl)
	} else {
		l.until = time.Time{}
	}
	l.mu.Unlock()
	return ok, err
}

// HeldUntil is when the lease may next go to another process, by this process's clock: the
// moment before its last successful Acquire or Renew was sent, plus the ttl. Zero when the
// last attempt failed or the lease was released. Without Redis it is still ttl from the last
// Acquire or Renew, so a caller can bound its work the same way either way.
func (l *Lease) HeldUntil() time.Time {
	if l == nil {
		return time.Time{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.until
}

// Release gives the lease up if this process holds it.
func (l *Lease) Release(ctx context.Context) {
	if l == nil {
		return
	}
	if l.scylla != nil {
		l.releaseScylla(ctx)
		return
	}
	l.mu.Lock()
	l.until = time.Time{}
	l.mu.Unlock()
	if l.rdb == nil {
		return
	}
	_ = leaseReleaseScript.Run(ctx, l.rdb, []string{l.key}, l.token).Err()
}

func token() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
