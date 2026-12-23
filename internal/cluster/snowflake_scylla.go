package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

const (
	snowflakeEpoch             int64 = 1288834974657
	snowflakeMaxTimestampDelta int64 = 1 << 41
	snowflakeMaxSeq            int32 = 4095
)

// ErrSnowflakeOwnershipLost indicates this process's fenced Scylla snowflake lease was
// taken over or released. Callers must fail closed and never fall back to a local sequence.
var ErrSnowflakeOwnershipLost = errors.New("snowflake ownership lost")

type scyllaSnowflakeConfig struct {
	leaseTTL   time.Duration
	renewEvery time.Duration
	wait       time.Duration
	now        func() time.Time
	onLost     func(nodeID int64)
	ownerToken string
}

func defaultScyllaSnowflakeConfig() scyllaSnowflakeConfig {
	host, _ := os.Hostname()
	return scyllaSnowflakeConfig{
		leaseTTL:   snowflakeLeaseTTL,
		renewEvery: snowflakeRenewEvery,
		wait:       snowflakeWait,
		now:        func() time.Time { return time.Now().UTC() },
		onLost: func(nodeID int64) {
			logger.Error("cluster", "scylla snowflake node id %d is now held by another process; stopping so ids cannot collide", nodeID)
			os.Exit(1)
		},
		ownerToken: host + "/" + token(),
	}
}

// ScyllaSnowflakeAllocator owns one fenced snowflake node_id in Scylla and dispenses
// strictly unique snowflake IDs from durably reserved stretches of time.
//
// last_ms in the table is the last millisecond reserved: the owner makes IDs up to it from
// memory, and whoever owns the node next starts above it, so nothing two owners make can
// collide whatever their clocks say or however long one was paused. A reservation reaches as
// far as the lease, and renewing the lease ahead of time renews it too - a global SERIAL
// write costs one or more round trips between regions, and no request should wait for one.
type ScyllaSnowflakeAllocator struct {
	session    gocqlx.Session
	nodeID     int64
	ownerToken string
	generation int64
	leaseTTL   time.Duration
	now        func() time.Time

	// reserveMu allows one reservation at a time, and is held across its round trips; mu
	// guards what follows and never is. Taken in that order.
	reserveMu sync.Mutex
	// asked is the furthest last_ms sent, answered or not; the next never goes below it.
	// Guarded by reserveMu, as is loaded: the previous owner's last_ms has been read.
	asked  int64
	loaded bool

	mu            sync.Mutex
	fenced        bool
	leaseUntil    time.Time
	reservedUntil int64 // last millisecond IDs may carry
	lastMS        int64 // of the last ID made, or the previous owner's last
	lastSeq       int32
}

// NodeID returns the leased snowflake node ID (0-1023).
func (a *ScyllaSnowflakeAllocator) NodeID() int64 { return a.nodeID }

// Generation returns the strictly monotonic fencing generation for this lease.
func (a *ScyllaSnowflakeAllocator) Generation() int64 { return a.generation }

// Next returns the next globally unique snowflake ID from this fenced allocator. It goes to
// the database only when the reservation ran out, which renewal keeps from happening.
func (a *ScyllaSnowflakeAllocator) Next(ctx context.Context) (int64, error) {
	for attempt := 0; attempt < 4; attempt++ {
		v, ok, err := a.take()
		if err != nil || ok {
			return v, err
		}
		if err := a.reserve(ctx, true); err != nil {
			return 0, err
		}
	}
	return 0, errors.New("snowflake reservation ran out while it was being made")
}

// take makes an ID from the current reservation; ok is false when there is none left.
func (a *ScyllaSnowflakeAllocator) take() (v int64, ok bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fenced {
		return 0, false, ErrSnowflakeOwnershipLost
	}
	now := a.now().UTC()
	if !now.Before(a.leaseUntil) {
		return 0, false, nil
	}
	ms, seq := now.UnixMilli(), int32(0)
	if ms <= a.lastMS { // the same millisecond, or a clock that went back
		ms, seq = a.lastMS, a.lastSeq+1
		if seq > snowflakeMaxSeq {
			ms, seq = ms+1, 0
		}
	}
	if ms > a.reservedUntil {
		return 0, false, nil
	}
	if ms < snowflakeEpoch || ms-snowflakeEpoch >= snowflakeMaxTimestampDelta {
		return 0, false, errors.New("snowflake timestamp out of range")
	}
	a.lastMS, a.lastSeq = ms, seq
	return composeSnowflake(ms, a.nodeID, int64(seq)), true, nil
}

// spent reports whether take has nothing left to give.
func (a *ScyllaSnowflakeAllocator) spent() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now().UTC()
	next := now.UnixMilli()
	if next <= a.lastMS {
		next = a.lastMS
		if a.lastSeq >= snowflakeMaxSeq {
			next++
		}
	}
	return !now.Before(a.leaseUntil) || next > a.reservedUntil
}

// reserve extends the lease and the reservation. ifSpent makes it a no-op when somebody
// else's just did, for a caller that waited behind it.
func (a *ScyllaSnowflakeAllocator) reserve(ctx context.Context, ifSpent bool) error {
	a.reserveMu.Lock()
	defer a.reserveMu.Unlock()
	a.mu.Lock()
	fenced := a.fenced
	a.mu.Unlock()
	if fenced {
		return ErrSnowflakeOwnershipLost
	}
	if ifSpent && a.loaded && !a.spent() {
		return nil
	}
	if !a.loaded {
		var owner string
		var gen, last int64
		err := a.session.Session.Query(
			"SELECT owner_token, generation, last_ms FROM snowflake_nodes WHERE node_id = ?",
			int(a.nodeID),
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&owner, &gen, &last)
		if err != nil && err != gocql.ErrNotFound {
			return err
		}
		if err == gocql.ErrNotFound || owner != a.ownerToken || gen != a.generation {
			a.fence()
			return ErrSnowflakeOwnershipLost
		}
		a.mu.Lock()
		// As if every ID of that millisecond were made: the first one here is after it.
		a.lastMS, a.lastSeq = last, snowflakeMaxSeq
		a.mu.Unlock()
		a.loaded, a.asked = true, last
	}

	now := a.now().UTC().Truncate(time.Millisecond)
	a.mu.Lock()
	from := max(now.UnixMilli(), a.lastMS)
	a.mu.Unlock()
	until := max(from+a.leaseTTL.Milliseconds(), a.asked)
	expiry := now.Add(a.leaseTTL)
	a.asked = until
	applied, err := a.session.Session.Query(
		"UPDATE snowflake_nodes SET last_ms = ?, last_seq = ?, lease_expires_at = ?, updated_at = ? WHERE node_id = ? IF owner_token = ? AND generation = ?",
		until, snowflakeMaxSeq, expiry, now, int(a.nodeID), a.ownerToken, a.generation,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return err // it may have been made all the same: nothing from it is used
	}
	if !applied {
		a.fence()
		return ErrSnowflakeOwnershipLost
	}
	a.mu.Lock()
	a.reservedUntil, a.leaseUntil = until, expiry
	a.mu.Unlock()
	return nil
}

func (a *ScyllaSnowflakeAllocator) fence() {
	a.mu.Lock()
	a.fenced = true
	a.mu.Unlock()
}

// Renew extends the Scylla lease, and the reservation with it, only while (owner_token,
// generation) remains ours.
func (a *ScyllaSnowflakeAllocator) Renew(ctx context.Context) (bool, error) {
	err := a.reserve(ctx, false)
	if errors.Is(err, ErrSnowflakeOwnershipLost) {
		return false, nil
	}
	return err == nil, err
}

// Release relinquishes the node lease cleanly while preserving generation, and gives back the
// part of the reservation nothing was made from, so the next owner starts just above the last
// ID instead of ahead of the clock.
func (a *ScyllaSnowflakeAllocator) Release(ctx context.Context) error {
	a.fence() // no ID is made from here on, not even while a renewal is on its way
	a.reserveMu.Lock()
	defer a.reserveMu.Unlock()
	a.mu.Lock()
	last := a.lastMS
	a.mu.Unlock()
	nowTime := a.now().UTC().Truncate(time.Millisecond)
	set, args := "", []interface{}{}
	if a.loaded {
		set, args = "last_ms = ?, last_seq = ?, ", append(args, last, snowflakeMaxSeq)
	}
	args = append(args, time.UnixMilli(0).UTC(), nowTime, int(a.nodeID), a.ownerToken, a.generation)
	_, err := a.session.Session.Query(
		"UPDATE snowflake_nodes SET "+set+"owner_token = '', lease_expires_at = ?, updated_at = ? WHERE node_id = ? IF owner_token = ? AND generation = ?",
		args...,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	return err
}

func composeSnowflake(ms, nodeID, seq int64) int64 {
	return ((ms - snowflakeEpoch) << 22) | (nodeID << 12) | seq
}

func acquireScyllaSnowflake(ctx context.Context, session gocqlx.Session, nodes SnowflakeNodes, cfg scyllaSnowflakeConfig) (*ScyllaSnowflakeAllocator, error) {
	candidates := []int64{nodes.Fixed}
	if nodes.Ranged {
		candidates = candidates[:0]
		n := nodes.Hi - nodes.Lo + 1
		start := rand.Int64N(n)
		for i := int64(0); i < n; i++ {
			candidates = append(candidates, nodes.Lo+(start+i)%n)
		}
	}
	deadline := time.Now().Add(cfg.wait)
	waited := false
	var lastErr error
	for {
		lastErr = nil
		for _, n := range candidates {
			alloc, ok, err := tryClaimScyllaSnowflakeNode(ctx, session, n, cfg)
			if err != nil {
				lastErr = fmt.Errorf("leasing scylla snowflake node id %d: %w", n, err)
				continue
			}
			if ok {
				return alloc, nil
			}
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return nil, lastErr
			}
			if nodes.Ranged {
				return nil, fmt.Errorf("every scylla snowflake node id in %d-%d is held by a running process: widen SNOWFLAKE_NODE_RANGE", nodes.Lo, nodes.Hi)
			}
			return nil, fmt.Errorf("SNOWFLAKE_NODE_ID %d is held by another running process in Scylla; give each API replica its own with SNOWFLAKE_NODE_RANGE", nodes.Fixed)
		}
		if !waited {
			if lastErr != nil {
				logger.Warn("cluster", "waiting up to %s for Scylla quorum to lease snowflake node id(s): %v", cfg.wait, lastErr)
			} else {
				logger.Warn("cluster", "scylla snowflake node id(s) in use; waiting up to %s for a previous process's lease to run out", cfg.wait)
			}
			waited = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(2*time.Second, max(50*time.Millisecond, cfg.wait/10))):
		}
	}
}

func tryClaimScyllaSnowflakeNode(ctx context.Context, session gocqlx.Session, nodeID int64, cfg scyllaSnowflakeConfig) (*ScyllaSnowflakeAllocator, bool, error) {
	nowTime := cfg.now().UTC().Truncate(time.Millisecond)
	expiry := nowTime.Add(cfg.leaseTTL)

	var owner string
	var gen int64
	var leaseExpires time.Time
	err := session.Session.Query(
		"SELECT owner_token, generation, lease_expires_at FROM snowflake_nodes WHERE node_id = ?",
		int(nodeID),
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&owner, &gen, &leaseExpires)
	if err == gocql.ErrNotFound {
		applied, insErr := session.Session.Query(
			"INSERT INTO snowflake_nodes (node_id, owner_token, generation, lease_expires_at, last_ms, last_seq, updated_at) VALUES (?, ?, 1, ?, 0, -1, ?) IF NOT EXISTS",
			int(nodeID), cfg.ownerToken, expiry, nowTime,
		).WithContext(ctx).MapScanCAS(map[string]interface{}{})
		if insErr != nil {
			return nil, false, insErr
		}
		if !applied {
			return nil, false, nil
		}
		return &ScyllaSnowflakeAllocator{
			session:    session,
			nodeID:     nodeID,
			ownerToken: cfg.ownerToken,
			generation: 1,
			leaseTTL:   cfg.leaseTTL,
			now:        cfg.now,
			leaseUntil: expiry,
		}, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if owner != "" && nowTime.Before(leaseExpires) {
		return nil, false, nil
	}
	nextGen := gen + 1
	applied, updErr := session.Session.Query(
		"UPDATE snowflake_nodes SET owner_token = ?, generation = ?, lease_expires_at = ?, updated_at = ? WHERE node_id = ? IF owner_token = ? AND generation = ? AND lease_expires_at = ?",
		cfg.ownerToken, nextGen, expiry, nowTime, int(nodeID), owner, gen, leaseExpires,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	if updErr != nil {
		return nil, false, updErr
	}
	if !applied {
		return nil, false, nil
	}
	return &ScyllaSnowflakeAllocator{
		session:    session,
		nodeID:     nodeID,
		ownerToken: cfg.ownerToken,
		generation: nextGen,
		leaseTTL:   cfg.leaseTTL,
		now:        cfg.now,
		leaseUntil: expiry,
	}, true, nil
}

// InitSnowflakeScylla claims a fenced snowflake node in Scylla (global SERIAL CAS) and
// installs a durable high-water sequencer with no Redis dependency.
func InitSnowflakeScylla(ctx context.Context, session gocqlx.Session, nodes SnowflakeNodes) (release func(), err error) {
	cfg := defaultScyllaSnowflakeConfig()
	alloc, err := acquireScyllaSnowflake(ctx, session, nodes, cfg)
	if err != nil {
		return nil, err
	}
	if err := alloc.reserve(ctx, false); err != nil {
		return nil, fmt.Errorf("reserving snowflake ids: %w", err)
	}
	id.Init(alloc.NodeID())
	id.SetSource(func() (int64, error) {
		allocCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return alloc.Next(allocCtx)
	})
	logger.Info("cluster", "scylla snowflake node id %d leased (generation %d)", alloc.NodeID(), alloc.Generation())
	renewCtx, stopRenew := context.WithCancel(ctx)
	keepSnowflakeScylla(renewCtx, alloc, cfg)
	return func() {
		stopRenew()
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = alloc.Release(rctx)
	}, nil
}

func keepSnowflakeScylla(ctx context.Context, alloc *ScyllaSnowflakeAllocator, cfg scyllaSnowflakeConfig) {
	safego.Go("cluster", func() {
		t := time.NewTicker(cfg.renewEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			ok, err := alloc.Renew(rctx)
			cancel()
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil:
				logger.Warn("cluster", "renewing scylla snowflake node id %d: %v", alloc.NodeID(), err)
			case !ok:
				cfg.onLost(alloc.NodeID())
				return
			}
		}
	})
}
