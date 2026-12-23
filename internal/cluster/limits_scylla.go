package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// ErrConnCapContention is returned when a bounded CAS retry loop for gateway
// connection caps cannot commit.
var ErrConnCapContention = errors.New("gateway connection cap CAS contention")

const connCapMaxAttempts = 12

var (
	scyllaRateLimiterAuthority atomic.Pointer[ScyllaRateLimiter]
	scyllaConnCapAuthority     atomic.Pointer[ScyllaConnCap]
)

// SetScyllaLimitsAuthority switches globally enforced security rate limits and
// cross-region gateway connection caps onto durable Scylla SERIAL CAS
// (migrations 072 and 073).
func SetScyllaLimitsAuthority(session gocqlx.Session) {
	scyllaRateLimiterAuthority.Store(NewScyllaRateLimiter(session))
	scyllaConnCapAuthority.Store(NewScyllaConnCap(session))
}

// ClearScyllaLimitsAuthority reverts rate limits and connection caps to Redis (tests).
func ClearScyllaLimitsAuthority() {
	scyllaRateLimiterAuthority.Store(nil)
	scyllaConnCapAuthority.Store(nil)
}

// ScyllaRateLimiterAuthority returns the active Scylla security rate limiter, if enabled.
func ScyllaRateLimiterAuthority() *ScyllaRateLimiter {
	return scyllaRateLimiterAuthority.Load()
}

// ScyllaConnCapAuthority returns the active Scylla gateway connection-cap store, if enabled.
func ScyllaConnCapAuthority() *ScyllaConnCap {
	return scyllaConnCapAuthority.Load()
}

// ScyllaRateLimiter enforces global fixed-window security rate limits across regions
// using Scylla SERIAL CAS on auth_ephemeral_state (migration 072).
type ScyllaRateLimiter struct {
	state *ScyllaAuthState
}

// NewScyllaRateLimiter creates a Scylla-backed global security rate limiter.
func NewScyllaRateLimiter(session gocqlx.Session) *ScyllaRateLimiter {
	return &ScyllaRateLimiter{state: NewScyllaAuthState(session)}
}

// Allow consumes one slot in (bucket, key) for window. Returns allowed=true if
// count <= max, or allowed=false with retryAfter if exceeded. Scylla errors fail closed.
func (r *ScyllaRateLimiter) Allow(ctx context.Context, bucket, key string, max int, window time.Duration) (bool, time.Duration, error) {
	count, expiresAt, err := r.state.IncrWithExpiry(ctx, "rl:"+bucket, key, window)
	if err != nil {
		return false, 0, err
	}
	if count <= int64(max) {
		return true, 0, nil
	}
	rem := expiresAt.Sub(r.state.nowUTC())
	if rem < time.Second {
		rem = time.Second
	}
	return false, rem, nil
}

// ScyllaConnCap enforces the global per-account WebSocket connection cap across
// all gateway nodes and regions using partition-level static-version SERIAL CAS
// on gateway_user_connections (migration 073).
type ScyllaConnCap struct {
	session gocqlx.Session
	now     func() time.Time
}

// NewScyllaConnCap creates a Scylla-backed cross-region connection-cap authority.
func NewScyllaConnCap(session gocqlx.Session) *ScyllaConnCap {
	return &ScyllaConnCap{
		session: session,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

func (c *ScyllaConnCap) nowUTC() time.Time {
	if c.now != nil {
		return c.now().UTC().Truncate(time.Millisecond)
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}

type connNodeRow struct {
	nodeID    string
	count     int
	expiresAt time.Time
}

func (c *ScyllaConnCap) readPartition(ctx context.Context, userID int64) (version int64, hasVersion bool, rows []connNodeRow, err error) {
	iter := c.session.Session.Query(
		"SELECT node_id, version, conn_count, lease_expires_at FROM gateway_user_connections WHERE user_id = ?",
		userID,
	).WithContext(ctx).Consistency(gocql.Serial).Iter()

	var nodeID string
	var ver *int64
	var count int
	var exp time.Time
	for iter.Scan(&nodeID, &ver, &count, &exp) {
		if ver != nil {
			version = *ver
			hasVersion = true
		}
		if nodeID != "" {
			rows = append(rows, connNodeRow{nodeID: nodeID, count: count, expiresAt: exp})
		}
	}
	if err := iter.Close(); err != nil {
		return 0, false, nil, err
	}
	return version, hasVersion, rows, nil
}

// Acquire atomically reserves one connection slot for userID on nodeID if the sum
// of live connections across all regions/nodes is strictly below max.
func (c *ScyllaConnCap) Acquire(ctx context.Context, userID int64, nodeID string, max int, ttl time.Duration) (bool, error) {
	if max <= 0 {
		return false, nil
	}
	for attempt := 0; attempt < connCapMaxAttempts; attempt++ {
		now := c.nowUTC()
		version, hasVersion, rows, err := c.readPartition(ctx, userID)
		if err != nil {
			return false, err
		}
		total := 0
		selfCount := 0
		for _, r := range rows {
			if r.count > 0 && now.Before(r.expiresAt) {
				total += r.count
				if r.nodeID == nodeID {
					selfCount = r.count
				}
			}
		}
		if total >= max {
			return false, nil
		}

		nextCount := selfCount + 1
		expiry := now.Add(ttl).UTC().Truncate(time.Millisecond)
		var applied bool
		if !hasVersion {
			applied, err = c.session.Session.Query(
				"UPDATE gateway_user_connections SET version = 1, conn_count = ?, lease_expires_at = ?, updated_at = ? WHERE user_id = ? AND node_id = ? IF version = NULL",
				nextCount, expiry, now, userID, nodeID,
			).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
		} else {
			applied, err = c.session.Session.Query(
				"UPDATE gateway_user_connections SET version = ?, conn_count = ?, lease_expires_at = ?, updated_at = ? WHERE user_id = ? AND node_id = ? IF version = ?",
				version+1, nextCount, expiry, now, userID, nodeID, version,
			).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
		}
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}
	}
	return false, ErrConnCapContention
}

// Release atomically decrements userID's connection count on nodeID.
func (c *ScyllaConnCap) Release(ctx context.Context, userID int64, nodeID string) error {
	for attempt := 0; attempt < connCapMaxAttempts; attempt++ {
		now := c.nowUTC()
		version, hasVersion, rows, err := c.readPartition(ctx, userID)
		if err != nil {
			return err
		}
		if !hasVersion {
			return nil
		}
		var selfRow *connNodeRow
		for i := range rows {
			if rows[i].nodeID == nodeID {
				selfRow = &rows[i]
				break
			}
		}
		if selfRow == nil || selfRow.count <= 0 {
			return nil
		}

		nextCount := selfRow.count - 1
		nextExp := selfRow.expiresAt
		if nextCount <= 0 {
			nextCount = 0
			nextExp = now
		}
		applied, err := c.session.Session.Query(
			"UPDATE gateway_user_connections SET version = ?, conn_count = ?, lease_expires_at = ?, updated_at = ? WHERE user_id = ? AND node_id = ? IF version = ?",
			version+1, nextCount, nextExp, now, userID, nodeID, version,
		).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return ErrConnCapContention
}

// Renew refreshes lease_expires_at for nodeID's active connections for userID
// without clobbering concurrent SERIAL Acquire/Release count updates.
func (c *ScyllaConnCap) Renew(ctx context.Context, userID int64, nodeID string, ttl time.Duration) error {
	now := c.nowUTC()
	expiry := now.Add(ttl).UTC().Truncate(time.Millisecond)
	_, err := c.session.Session.Query(
		"UPDATE gateway_user_connections SET lease_expires_at = ?, updated_at = ? WHERE user_id = ? AND node_id = ? IF conn_count > 0",
		expiry, now, userID, nodeID,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	return err
}

// HeldElsewhere reports whether a gateway other than nodeID, in any region, holds a live
// connection of the user's.
func (c *ScyllaConnCap) HeldElsewhere(ctx context.Context, userID int64, nodeID string) (bool, error) {
	_, _, rows, err := c.readPartition(ctx, userID)
	if err != nil {
		return false, err
	}
	now := c.nowUTC()
	for _, r := range rows {
		if r.nodeID != nodeID && r.count > 0 && now.Before(r.expiresAt) {
			return true, nil
		}
	}
	return false, nil
}
