package cluster

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

var scyllaLeaseSession atomic.Pointer[gocqlx.Session]

// SetScyllaLeaseAuthority switches cluster.Claim, cluster.NewLease, and federation
// replay-nonce deduplication onto durable Scylla SERIAL CAS tables (migration 071).
func SetScyllaLeaseAuthority(session gocqlx.Session) {
	s := session
	scyllaLeaseSession.Store(&s)
}

// ClearScyllaLeaseAuthority reverts cluster helpers to Redis/single-process mode (tests).
func ClearScyllaLeaseAuthority() {
	scyllaLeaseSession.Store(nil)
}

// ScyllaLeaseAuthority returns the active Scylla session for durable leases/nonces, if any.
func ScyllaLeaseAuthority() *gocqlx.Session {
	return scyllaLeaseSession.Load()
}

// NewScyllaLease creates a fenced Scylla-backed lease directly without mutating global state.
func NewScyllaLease(session gocqlx.Session, name string, ttl time.Duration) *Lease {
	s := session
	return &Lease{
		scylla: &s,
		key:    name,
		ttl:    ttl,
		token:  token(),
		now:    func() time.Time { return time.Now().UTC() },
	}
}

func scyllaClaim(ctx context.Context, session gocqlx.Session, name string, every time.Duration, nowFn func() time.Time) bool {
	ttl := every * 9 / 10
	if ttl < time.Second {
		ttl = time.Second
	}
	now := nowFn().UTC().Truncate(time.Millisecond)
	expiry := now.Add(ttl)
	tok := token()

	var owner string
	var gen int64
	var leaseExpires time.Time
	err := session.Session.Query(
		"SELECT owner_token, generation, lease_expires_at FROM cluster_leases WHERE name = ?",
		name,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&owner, &gen, &leaseExpires)
	if err == gocql.ErrNotFound {
		applied, insErr := session.Session.Query(
			"INSERT INTO cluster_leases (name, owner_token, generation, lease_expires_at, updated_at) VALUES (?, ?, 1, ?, ?) IF NOT EXISTS",
			name, tok, expiry, now,
		).WithContext(ctx).MapScanCAS(map[string]interface{}{})
		return insErr == nil && applied
	}
	if err != nil {
		return false
	}
	if owner != "" && now.Before(leaseExpires) {
		return false
	}
	applied, updErr := session.Session.Query(
		"UPDATE cluster_leases SET owner_token = ?, generation = ?, lease_expires_at = ?, updated_at = ? WHERE name = ? IF owner_token = ? AND generation = ? AND lease_expires_at = ?",
		tok, gen+1, expiry, now, name, owner, gen, leaseExpires,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	return updErr == nil && applied
}

func (l *Lease) scyllaNow() time.Time {
	if l.now != nil {
		return l.now().UTC()
	}
	return time.Now().UTC()
}

func (l *Lease) acquireScylla(ctx context.Context) (bool, error) {
	start := l.scyllaNow().Truncate(time.Millisecond)
	expiry := start.Add(l.ttl)

	var owner string
	var gen int64
	var leaseExpires time.Time
	err := l.scylla.Session.Query(
		"SELECT owner_token, generation, lease_expires_at FROM cluster_leases WHERE name = ?",
		l.key,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&owner, &gen, &leaseExpires)
	if err == gocql.ErrNotFound {
		applied, insErr := l.scylla.Session.Query(
			"INSERT INTO cluster_leases (name, owner_token, generation, lease_expires_at, updated_at) VALUES (?, ?, 1, ?, ?) IF NOT EXISTS",
			l.key, l.token, expiry, start,
		).WithContext(ctx).MapScanCAS(map[string]interface{}{})
		l.mu.Lock()
		if insErr == nil && applied {
			l.generation = 1
			l.until = expiry
		} else {
			l.until = time.Time{}
		}
		l.mu.Unlock()
		return insErr == nil && applied, insErr
	}
	if err != nil {
		l.mu.Lock()
		l.until = time.Time{}
		l.mu.Unlock()
		return false, err
	}
	if owner == l.token {
		applied, updErr := l.scylla.Session.Query(
			"UPDATE cluster_leases SET lease_expires_at = ?, updated_at = ? WHERE name = ? IF owner_token = ? AND generation = ?",
			expiry, start, l.key, l.token, gen,
		).WithContext(ctx).MapScanCAS(map[string]interface{}{})
		l.mu.Lock()
		if updErr == nil && applied {
			l.generation = gen
			l.until = expiry
		} else {
			l.until = time.Time{}
		}
		l.mu.Unlock()
		return updErr == nil && applied, updErr
	}
	if owner != "" && start.Before(leaseExpires) {
		l.mu.Lock()
		l.until = time.Time{}
		l.mu.Unlock()
		return false, nil
	}
	nextGen := gen + 1
	applied, updErr := l.scylla.Session.Query(
		"UPDATE cluster_leases SET owner_token = ?, generation = ?, lease_expires_at = ?, updated_at = ? WHERE name = ? IF owner_token = ? AND generation = ? AND lease_expires_at = ?",
		l.token, nextGen, expiry, start, l.key, owner, gen, leaseExpires,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	l.mu.Lock()
	if updErr == nil && applied {
		l.generation = nextGen
		l.until = expiry
	} else {
		l.until = time.Time{}
	}
	l.mu.Unlock()
	return updErr == nil && applied, updErr
}

func (l *Lease) renewScylla(ctx context.Context) (bool, error) {
	start := l.scyllaNow().Truncate(time.Millisecond)
	l.mu.Lock()
	gen := l.generation
	prevUntil := l.until
	l.mu.Unlock()
	// Continuous ownership required: a lease that already lapsed (even if nobody else
	// took it yet) must fail Renew so the caller restarts cleanly from Acquire.
	if gen <= 0 || prevUntil.IsZero() || !start.Before(prevUntil) {
		l.mu.Lock()
		l.until = time.Time{}
		l.mu.Unlock()
		return false, nil
	}
	expiry := start.Add(l.ttl)
	applied, err := l.scylla.Session.Query(
		"UPDATE cluster_leases SET lease_expires_at = ?, updated_at = ? WHERE name = ? IF owner_token = ? AND generation = ?",
		expiry, start, l.key, l.token, gen,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	l.mu.Lock()
	if err == nil && applied {
		l.until = expiry
	} else {
		l.until = time.Time{}
	}
	l.mu.Unlock()
	return err == nil && applied, err
}

func (l *Lease) releaseScylla(ctx context.Context) {
	l.mu.Lock()
	gen := l.generation
	l.until = time.Time{}
	l.mu.Unlock()
	if gen <= 0 {
		return
	}
	now := l.scyllaNow().Truncate(time.Millisecond)
	_, _ = l.scylla.Session.Query(
		"UPDATE cluster_leases SET owner_token = '', lease_expires_at = ?, updated_at = ? WHERE name = ? IF owner_token = ? AND generation = ?",
		time.UnixMilli(0).UTC(), now, l.key, l.token, gen,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
}

// ClaimFederationNonce records a signed federation request's (domain, nonce) in Scylla
// with global SERIAL uniqueness and TTL so replays are rejected across all regions.
func ClaimFederationNonce(ctx context.Context, session gocqlx.Session, domain, nonce string, ttl time.Duration) (bool, error) {
	ttlSeconds := int(ttl.Seconds())
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}
	applied, err := session.Session.Query(
		"INSERT INTO federation_nonces (domain, nonce, seen_at) VALUES (?, ?, ?) IF NOT EXISTS USING TTL ?",
		domain, nonce, time.Now().UTC(), ttlSeconds,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	return applied, err
}

// BeginListWrite serializes a bounded list's capacity check and insert across
// API replicas. These short claims need no generation history. Expire the
// entire row so a crash cannot leave a permanent record of an account's lists.
// Callers use quorum for both the count and the insert, then release before
// publishing. The work deadline includes time spent waiting for the lease.
func BeginListWrite(ctx context.Context, session gocqlx.Session, name string) (context.Context, func(), error) {
	work, cancel := context.WithTimeout(ctx, 10*time.Second)
	key, owner := "list:"+name, token()
	for delay := 10 * time.Millisecond; ; delay = min(delay*2, 250*time.Millisecond) {
		q := session.Session.Query("INSERT INTO cluster_leases (name, owner_token) VALUES (?, ?) IF NOT EXISTS USING TTL 60", key, owner).
			WithContext(work).SerialConsistency(gocql.Serial)
		ok, err := q.MapScanCAS(map[string]any{})
		q.Release()
		if err != nil {
			cancel()
			return nil, nil, err
		}
		if ok {
			break
		}
		select {
		case <-work.Done():
			cancel()
			return nil, nil, work.Err()
		case <-time.After(delay):
		}
	}
	return work, func() {
		cancel()
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		q := session.Session.Query("DELETE FROM cluster_leases WHERE name = ? IF owner_token = ?", key, owner).
			WithContext(cleanup).SerialConsistency(gocql.Serial)
		defer q.Release()
		_, _ = q.MapScanCAS(map[string]any{})
	}, nil
}
