package cluster

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

// ErrAuthStateContention is returned when a bounded CAS retry loop cannot commit.
var ErrAuthStateContention = errors.New("auth ephemeral state CAS contention")

const authStateIncrMaxAttempts = 12

var scyllaAuthStateAuthority atomic.Pointer[ScyllaAuthState]

// SetScyllaAuthStateAuthority switches opt-in single-use auth/security state
// (SSO state/tickets/step-up, Altcha replay guard, MFA/WebAuthn ceremonies,
// TOTP replay guard, and email tokens/cooldowns) onto durable Scylla SERIAL CAS
// (migration 072).
func SetScyllaAuthStateAuthority(session gocqlx.Session) {
	scyllaAuthStateAuthority.Store(NewScyllaAuthState(session))
}

// ClearScyllaAuthStateAuthority reverts auth ephemeral state to Redis (tests).
func ClearScyllaAuthStateAuthority() {
	scyllaAuthStateAuthority.Store(nil)
}

// ScyllaAuthStateAuthority returns the active Scylla auth-state authority, if enabled.
func ScyllaAuthStateAuthority() *ScyllaAuthState {
	return scyllaAuthStateAuthority.Load()
}

// ScyllaAuthState stores short-lived security/auth state in ScyllaDB with
// explicit expiry timestamps and SERIAL CAS for single-use operations.
type ScyllaAuthState struct {
	session gocqlx.Session
	now     func() time.Time
}

// NewScyllaAuthState creates a Scylla-backed ephemeral auth state store.
func NewScyllaAuthState(session gocqlx.Session) *ScyllaAuthState {
	return &ScyllaAuthState{
		session: session,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

func (s *ScyllaAuthState) nowUTC() time.Time {
	if s.now != nil {
		return s.now().UTC().Truncate(time.Millisecond)
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}

func ttlSeconds(ttl time.Duration) int {
	sec := int(math.Ceil(ttl.Seconds()))
	if sec < 1 {
		sec = 1
	}
	return sec
}

// Put writes value under (namespace, key) for ttl, overwriting any existing entry.
func (s *ScyllaAuthState) Put(ctx context.Context, namespace, key string, val []byte, ttl time.Duration) error {
	now := s.nowUTC()
	expiresAt := now.Add(ttl).UTC().Truncate(time.Millisecond)
	return s.session.Session.Query(
		"INSERT INTO auth_ephemeral_state (namespace, key, value, count, expires_at) VALUES (?, ?, ?, 0, ?) USING TTL ?",
		namespace, key, val, expiresAt, ttlSeconds(ttl),
	).WithContext(ctx).Consistency(gocql.Quorum).Exec()
}

// Get reads the live value for (namespace, key). Expired or absent entries return nil, false, nil.
func (s *ScyllaAuthState) Get(ctx context.Context, namespace, key string) ([]byte, bool, error) {
	var val []byte
	var expiresAt time.Time
	err := s.session.Session.Query(
		"SELECT value, expires_at FROM auth_ephemeral_state WHERE namespace = ? AND key = ?",
		namespace, key,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&val, &expiresAt)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !expiresAt.IsZero() && !s.nowUTC().Before(expiresAt) {
		return nil, false, nil
	}
	return val, true, nil
}

// Take atomically reads and deletes a live entry using SERIAL CAS. Exactly one
// concurrent caller wins; replays and expired entries return nil, false, nil.
func (s *ScyllaAuthState) Take(ctx context.Context, namespace, key string) ([]byte, bool, error) {
	var val []byte
	var expiresAt time.Time
	err := s.session.Session.Query(
		"SELECT value, expires_at FROM auth_ephemeral_state WHERE namespace = ? AND key = ?",
		namespace, key,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&val, &expiresAt)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !expiresAt.IsZero() && !s.nowUTC().Before(expiresAt) {
		return nil, false, nil
	}
	applied, err := s.session.Session.Query(
		"DELETE FROM auth_ephemeral_state WHERE namespace = ? AND key = ? IF value = ? AND expires_at = ?",
		namespace, key, val, expiresAt,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return nil, false, err
	}
	if !applied {
		return nil, false, nil
	}
	return bytes.Clone(val), true, nil
}

// ClaimOnce atomically claims (namespace, key) for ttl if absent or expired
// (global SERIAL SetNX). Returns true only for the winning caller.
func (s *ScyllaAuthState) ClaimOnce(ctx context.Context, namespace, key string, ttl time.Duration) (bool, error) {
	now := s.nowUTC()
	expiresAt := now.Add(ttl).UTC().Truncate(time.Millisecond)
	ttlSec := ttlSeconds(ttl)

	existing := map[string]interface{}{}
	applied, err := s.session.Session.Query(
		"INSERT INTO auth_ephemeral_state (namespace, key, value, count, expires_at) VALUES (?, ?, ?, 1, ?) IF NOT EXISTS USING TTL ?",
		namespace, key, []byte{1}, expiresAt, ttlSec,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(existing)
	if err != nil {
		return false, err
	}
	if applied {
		return true, nil
	}

	prevExpires, ok := existing["expires_at"].(time.Time)
	if !ok || prevExpires.IsZero() || now.Before(prevExpires) {
		return false, nil
	}

	// Existing row has passed its explicit expiry timestamp before Scylla TTL GC.
	applied, err = s.session.Session.Query(
		"UPDATE auth_ephemeral_state USING TTL ? SET value = ?, count = 1, expires_at = ? WHERE namespace = ? AND key = ? IF expires_at = ?",
		ttlSec, []byte{1}, expiresAt, namespace, key, prevExpires,
	).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// Incr atomically increments a TTL-scoped counter using SERIAL CAS and returns
// the new count. If the entry is absent or expired, it starts at 1 with ttl.
func (s *ScyllaAuthState) Incr(ctx context.Context, namespace, key string, ttl time.Duration) (int64, error) {
	n, _, err := s.IncrWithExpiry(ctx, namespace, key, ttl)
	return n, err
}

// IncrWithExpiry atomically increments a TTL-scoped counter using SERIAL CAS and
// returns both the new count and the window's expiration timestamp.
func (s *ScyllaAuthState) IncrWithExpiry(ctx context.Context, namespace, key string, ttl time.Duration) (int64, time.Time, error) {
	for attempt := 0; attempt < authStateIncrMaxAttempts; attempt++ {
		now := s.nowUTC()
		var count int64
		var expiresAt time.Time
		err := s.session.Session.Query(
			"SELECT count, expires_at FROM auth_ephemeral_state WHERE namespace = ? AND key = ?",
			namespace, key,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&count, &expiresAt)
		if errors.Is(err, gocql.ErrNotFound) {
			newExp := now.Add(ttl).UTC().Truncate(time.Millisecond)
			applied, insErr := s.session.Session.Query(
				"INSERT INTO auth_ephemeral_state (namespace, key, value, count, expires_at) VALUES (?, ?, ?, 1, ?) IF NOT EXISTS USING TTL ?",
				namespace, key, []byte{}, newExp, ttlSeconds(ttl),
			).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
			if insErr != nil {
				return 0, time.Time{}, insErr
			}
			if applied {
				return 1, newExp, nil
			}
			continue
		}
		if err != nil {
			return 0, time.Time{}, err
		}
		if expiresAt.IsZero() || !now.Before(expiresAt) {
			newExp := now.Add(ttl).UTC().Truncate(time.Millisecond)
			applied, updErr := s.session.Session.Query(
				"UPDATE auth_ephemeral_state USING TTL ? SET count = 1, expires_at = ? WHERE namespace = ? AND key = ? IF count = ? AND expires_at = ?",
				ttlSeconds(ttl), newExp, namespace, key, count, expiresAt,
			).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
			if updErr != nil {
				return 0, time.Time{}, updErr
			}
			if applied {
				return 1, newExp, nil
			}
			continue
		}

		next := count + 1
		rem := expiresAt.Sub(now)
		applied, updErr := s.session.Session.Query(
			"UPDATE auth_ephemeral_state USING TTL ? SET count = ? WHERE namespace = ? AND key = ? IF count = ? AND expires_at = ?",
			ttlSeconds(rem), next, namespace, key, count, expiresAt,
		).WithContext(ctx).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
		if updErr != nil {
			return 0, time.Time{}, updErr
		}
		if applied {
			return next, expiresAt, nil
		}
		select {
		case <-ctx.Done():
			return 0, time.Time{}, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 15 * time.Millisecond):
		}
	}
	return 0, time.Time{}, ErrAuthStateContention
}

// Del deletes one or more keys in namespace at QUORUM.
func (s *ScyllaAuthState) Del(ctx context.Context, namespace string, keys ...string) error {
	for _, key := range keys {
		if key == "" {
			continue
		}
		if err := s.session.Session.Query(
			"DELETE FROM auth_ephemeral_state WHERE namespace = ? AND key = ?",
			namespace, key,
		).WithContext(ctx).Consistency(gocql.Quorum).Exec(); err != nil {
			return err
		}
	}
	return nil
}
