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
	scyllaSnowflakeBatchSize   int32 = 64
)

// ErrSnowflakeOwnershipLost indicates this process's fenced Scylla snowflake lease was
// taken over or released. Callers must fail closed and never fall back to a local sequence.
var ErrSnowflakeOwnershipLost = errors.New("snowflake ownership lost")

type scyllaSnowflakeConfig struct {
	leaseTTL   time.Duration
	renewEvery time.Duration
	wait       time.Duration
	batchSize  int32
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
		batchSize:  scyllaSnowflakeBatchSize,
		now:        func() time.Time { return time.Now().UTC() },
		onLost: func(nodeID int64) {
			logger.Error("cluster", "scylla snowflake node id %d is now held by another process; stopping so ids cannot collide", nodeID)
			os.Exit(1)
		},
		ownerToken: host + "/" + token(),
	}
}

// ScyllaSnowflakeAllocator owns one fenced snowflake node_id in Scylla and dispenses
// strictly unique snowflake IDs from durably reserved high-water windows.
type ScyllaSnowflakeAllocator struct {
	session    gocqlx.Session
	nodeID     int64
	ownerToken string
	generation int64
	batchSize  int32
	leaseTTL   time.Duration
	now        func() time.Time

	mu         sync.Mutex
	fenced     bool
	leaseUntil time.Time
	curMS      int64
	nextSeq    int32
	endSeq     int32
}

// NodeID returns the leased snowflake node ID (0-1023).
func (a *ScyllaSnowflakeAllocator) NodeID() int64 { return a.nodeID }

// Generation returns the strictly monotonic fencing generation for this lease.
func (a *ScyllaSnowflakeAllocator) Generation() int64 { return a.generation }

// Next returns the next globally unique snowflake ID from this fenced allocator.
func (a *ScyllaSnowflakeAllocator) Next(ctx context.Context) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fenced {
		return 0, ErrSnowflakeOwnershipLost
	}
	nowTime := a.now().UTC()
	if a.nextSeq > a.endSeq || nowTime.UnixMilli() > a.curMS || !nowTime.Before(a.leaseUntil) {
		if err := a.reserveBatchLocked(ctx); err != nil {
			return 0, err
		}
	}
	seq := a.nextSeq
	a.nextSeq++
	return composeSnowflake(a.curMS, a.nodeID, int64(seq)), nil
}

func (a *ScyllaSnowflakeAllocator) reserveBatchLocked(ctx context.Context) error {
	for attempt := 0; attempt < 4; attempt++ {
		var owner string
		var gen int64
		var dbLastMS int64
		var dbLastSeq int32
		err := a.session.Session.Query(
			"SELECT owner_token, generation, last_ms, last_seq FROM snowflake_nodes WHERE node_id = ?",
			int(a.nodeID),
		).WithContext(ctx).Consistency(gocql.Quorum).Scan(&owner, &gen, &dbLastMS, &dbLastSeq)
		if err == gocql.ErrNotFound {
			a.fenced = true
			a.endSeq = -1
			return ErrSnowflakeOwnershipLost
		}
		if err != nil {
			return err
		}
		if owner != a.ownerToken || gen != a.generation {
			a.fenced = true
			a.endSeq = -1
			return ErrSnowflakeOwnershipLost
		}

		nowTime := a.now().UTC().Truncate(time.Millisecond)
		nowMS := nowTime.UnixMilli()
		var startMS int64
		var startSeq int32
		switch {
		case nowMS > dbLastMS:
			startMS = nowMS
			startSeq = 0
		case dbLastSeq < snowflakeMaxSeq:
			startMS = dbLastMS
			startSeq = dbLastSeq + 1
		default:
			startMS = dbLastMS + 1
			startSeq = 0
		}
		if startMS < snowflakeEpoch || startMS-snowflakeEpoch >= snowflakeMaxTimestampDelta {
			return errors.New("snowflake timestamp out of range")
		}
		endSeq := startSeq + a.batchSize - 1
		if endSeq > snowflakeMaxSeq {
			endSeq = snowflakeMaxSeq
		}
		newExpiry := nowTime.Add(a.leaseTTL)
		applied, err := a.session.Session.Query(
			"UPDATE snowflake_nodes SET last_ms = ?, last_seq = ?, lease_expires_at = ?, updated_at = ? WHERE node_id = ? IF owner_token = ? AND generation = ? AND last_ms = ? AND last_seq = ?",
			startMS, endSeq, newExpiry, nowTime, int(a.nodeID), a.ownerToken, a.generation, dbLastMS, dbLastSeq,
		).WithContext(ctx).MapScanCAS(map[string]interface{}{})
		if err != nil {
			return err
		}
		if applied {
			a.curMS = startMS
			a.nextSeq = startSeq
			a.endSeq = endSeq
			a.leaseUntil = newExpiry
			return nil
		}
	}
	return ErrSnowflakeOwnershipLost
}

// Renew extends the Scylla lease only while (owner_token, generation) remains ours.
func (a *ScyllaSnowflakeAllocator) Renew(ctx context.Context) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fenced {
		return false, nil
	}
	nowTime := a.now().UTC().Truncate(time.Millisecond)
	newExpiry := nowTime.Add(a.leaseTTL)
	applied, err := a.session.Session.Query(
		"UPDATE snowflake_nodes SET lease_expires_at = ?, updated_at = ? WHERE node_id = ? IF owner_token = ? AND generation = ?",
		newExpiry, nowTime, int(a.nodeID), a.ownerToken, a.generation,
	).WithContext(ctx).MapScanCAS(map[string]interface{}{})
	if err != nil {
		return false, err
	}
	if !applied {
		a.fenced = true
		a.endSeq = -1
		return false, nil
	}
	a.leaseUntil = newExpiry
	return true, nil
}

// Release relinquishes the node lease cleanly while preserving generation and the durable
// (last_ms, last_seq) high-water mark so the next owner starts strictly above it.
func (a *ScyllaSnowflakeAllocator) Release(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fenced = true
	a.endSeq = -1
	nowTime := a.now().UTC().Truncate(time.Millisecond)
	_, err := a.session.Session.Query(
		"UPDATE snowflake_nodes SET owner_token = '', lease_expires_at = ?, updated_at = ? WHERE node_id = ? IF owner_token = ? AND generation = ?",
		time.UnixMilli(0).UTC(), nowTime, int(a.nodeID), a.ownerToken, a.generation,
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
			batchSize:  cfg.batchSize,
			leaseTTL:   cfg.leaseTTL,
			now:        cfg.now,
			leaseUntil: expiry,
			endSeq:     -1,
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
		batchSize:  cfg.batchSize,
		leaseTTL:   cfg.leaseTTL,
		now:        cfg.now,
		leaseUntil: expiry,
		endSeq:     -1,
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
