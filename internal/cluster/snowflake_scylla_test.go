package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"
)

func liveClusterScylla(t *testing.T) gocqlx.Session {
	t.Helper()
	address := os.Getenv("CLUSTER_TEST_SCYLLA")
	if address == "" {
		t.Skip("set CLUSTER_TEST_SCYLLA=host:port")
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Timeout = 10 * time.Second
	cluster.Consistency = gocql.Quorum
	cluster.SerialConsistency = gocql.Serial
	admin, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	keyspace := fmt.Sprintf("equinox_test_cluster_%d", time.Now().UnixNano())
	stmt := "CREATE KEYSPACE " + keyspace + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1} AND tablets = {'enabled':false}"
	err = admin.ExecStmt(stmt)
	if err != nil && strings.Contains(err.Error(), "Unknown property 'tablets'") {
		err = admin.ExecStmt(strings.TrimSuffix(stmt, " AND tablets = {'enabled':false}"))
	}
	if err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.ExecStmt("DROP KEYSPACE " + keyspace); admin.Close() })
	cluster.Keyspace = keyspace
	session, err := gocqlx.WrapSession(cluster.CreateSession())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	if err := session.ExecStmt(`CREATE TABLE snowflake_nodes (
		node_id int PRIMARY KEY,
		owner_token text,
		generation bigint,
		lease_expires_at timestamp,
		last_ms bigint,
		last_seq int,
		updated_at timestamp
	)`); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestLiveScyllaSnowflakeExclusiveClaimAndRange(t *testing.T) {
	session := liveClusterScylla(t)
	ctx := context.Background()

	// 8 concurrent contenders for one fixed node_id: exactly 1 must win.
	var wg sync.WaitGroup
	winners := make(chan *ScyllaSnowflakeAllocator, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfg := defaultScyllaSnowflakeConfig()
			cfg.wait = 150 * time.Millisecond
			cfg.ownerToken = fmt.Sprintf("contender-%d", idx)
			alloc, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 5}, cfg)
			if err == nil {
				winners <- alloc
			}
		}(i)
	}
	wg.Wait()
	close(winners)
	var got []*ScyllaSnowflakeAllocator
	for w := range winners {
		got = append(got, w)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 winner for fixed node 5, got %d", len(got))
	}

	// Range 100-103: 4 concurrent replicas get 4 distinct node IDs; a 5th fails.
	claimed := make(chan int64, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfg := defaultScyllaSnowflakeConfig()
			cfg.wait = 2 * time.Second
			cfg.ownerToken = fmt.Sprintf("range-%d", idx)
			alloc, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Lo: 100, Hi: 103, Ranged: true}, cfg)
			if err != nil {
				t.Errorf("range replica %d failed: %v", idx, err)
				return
			}
			claimed <- alloc.NodeID()
		}(i)
	}
	wg.Wait()
	close(claimed)
	seen := map[int64]bool{}
	for nid := range claimed {
		if nid < 100 || nid > 103 {
			t.Fatalf("node id %d outside range 100-103", nid)
		}
		if seen[nid] {
			t.Fatalf("duplicate node id %d claimed", nid)
		}
		seen[nid] = true
	}
	if len(seen) != 4 {
		t.Fatalf("expected 4 distinct ranged node IDs, got %d", len(seen))
	}
	cfg := defaultScyllaSnowflakeConfig()
	cfg.wait = 150 * time.Millisecond
	cfg.ownerToken = "range-overflow"
	if _, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Lo: 100, Hi: 103, Ranged: true}, cfg); err == nil {
		t.Fatal("5th replica unexpectedly claimed from exhausted 4-node range")
	}
}

func TestLiveScyllaSnowflakeTakeoverPauseAndClockSkew(t *testing.T) {
	session := liveClusterScylla(t)
	ctx := context.Background()

	baseTime := time.Now().UTC().Truncate(time.Millisecond)
	clockA := baseTime
	cfgA := defaultScyllaSnowflakeConfig()
	cfgA.leaseTTL = 10 * time.Second
	cfgA.wait = 100 * time.Millisecond
	cfgA.ownerToken = "holder-A"
	cfgA.now = func() time.Time { return clockA }

	allocA, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 7}, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	var maxA int64
	for i := 0; i < 40; i++ {
		v, err := allocA.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if seen[v] {
			t.Fatalf("duplicate ID from holder A: %d", v)
		}
		seen[v] = true
		if v > maxA {
			maxA = v
		}
	}

	// Simulate Holder A pausing past leaseTTL (e.g. SIGSTOP) while Holder B takes over
	// once the lease expires, then experiences a 10-second backwards clock skew.
	clockB := baseTime.Add(15 * time.Second)
	cfgB := defaultScyllaSnowflakeConfig()
	cfgB.leaseTTL = 10 * time.Second
	cfgB.wait = 100 * time.Millisecond
	cfgB.ownerToken = "holder-B"
	cfgB.now = func() time.Time { return clockB }

	allocB, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 7}, cfgB)
	if err != nil {
		t.Fatal(err)
	}
	if allocB.Generation() != allocA.Generation()+1 {
		t.Fatalf("expected generation %d, got %d", allocA.Generation()+1, allocB.Generation())
	}
	// Skew B's clock 20s backwards (10s before baseTime!) before reserving IDs.
	clockB = baseTime.Add(-10 * time.Second)
	for i := 0; i < 40; i++ {
		v, err := allocB.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if seen[v] || v <= maxA {
			t.Fatalf("holder B ID %d collided or regressed against holder A max %d", v, maxA)
		}
		seen[v] = true
	}

	// Paused Holder A wakes up past its lease: must fail closed and never release B's lease.
	clockA = baseTime.Add(20 * time.Second)
	if _, err := allocA.Next(ctx); !errors.Is(err, ErrSnowflakeOwnershipLost) {
		t.Fatalf("paused holder A Next want ErrSnowflakeOwnershipLost, got %v", err)
	}
	if ok, err := allocA.Renew(ctx); err != nil || ok {
		t.Fatalf("paused holder A Renew want (false, nil), got (%v, %v)", ok, err)
	}
	_ = allocA.Release(ctx)

	// Holder B still owns node 7 and continues issuing unique IDs.
	v, err := allocB.Next(ctx)
	if err != nil {
		t.Fatalf("holder B damaged by stale holder A release: %v", err)
	}
	if seen[v] {
		t.Fatalf("duplicate ID from holder B after stale release: %d", v)
	}
}

func TestLiveScyllaSnowflakeCleanReleaseAndSeqRollover(t *testing.T) {
	session := liveClusterScylla(t)
	ctx := context.Background()

	frozen := time.Now().UTC().Truncate(time.Millisecond)
	cfgA := defaultScyllaSnowflakeConfig()
	cfgA.ownerToken = "rollover-A"
	cfgA.now = func() time.Time { return frozen }

	allocA, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 9}, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	var prev int64
	for i := 0; i < 4105; i++ {
		v, err := allocA.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if v <= prev {
			t.Fatalf("non-monotonic ID at %d: %d <= %d", i, v, prev)
		}
		prev = v
	}
	if err := allocA.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// Immediate re-claim at the exact same frozen clock must continue strictly above prev.
	cfgB := defaultScyllaSnowflakeConfig()
	cfgB.wait = 100 * time.Millisecond
	cfgB.ownerToken = "rollover-B"
	cfgB.now = func() time.Time { return frozen }

	allocB, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 9}, cfgB)
	if err != nil {
		t.Fatal(err)
	}
	if allocB.Generation() != allocA.Generation()+1 {
		t.Fatalf("expected generation %d, got %d", allocA.Generation()+1, allocB.Generation())
	}
	for i := 0; i < 64; i++ {
		v, err := allocB.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if v <= prev {
			t.Fatalf("re-claimed holder regressed at %d: %d <= %d", i, v, prev)
		}
		prev = v
	}
}

// A reservation whose answer was lost may have been made: nothing is made from it, and the
// next owner starts above it.
func TestLiveScyllaSnowflakeUncertainReplySkipsWithoutDuplicate(t *testing.T) {
	session := liveClusterScylla(t)
	ctx := context.Background()

	clock := time.Now().UTC().Truncate(time.Millisecond)
	cfg := defaultScyllaSnowflakeConfig()
	cfg.ownerToken = "uncertain-A"
	cfg.now = func() time.Time { return clock }
	alloc, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 11}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alloc.Next(ctx); err != nil {
		t.Fatal(err)
	}
	lost := clock.Add(time.Hour).UnixMilli()
	if err := session.Session.Query("UPDATE snowflake_nodes SET last_ms = ?, lease_expires_at = ? WHERE node_id = 11", lost, clock).WithContext(ctx).Exec(); err != nil {
		t.Fatal(err)
	}
	last, err := alloc.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ms := (last >> 22) + snowflakeEpoch; ms != clock.UnixMilli() {
		t.Fatalf("made an ID for %d from a reservation nobody confirmed", ms)
	}
	cfg.ownerToken, cfg.wait = "uncertain-B", 100*time.Millisecond
	next, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 11}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := next.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ms := (v >> 22) + snowflakeEpoch; ms <= lost {
		t.Fatalf("the next owner started at %d, inside the uncertain reservation up to %d", ms, lost)
	}
}

// IDs are made from memory: with the database gone, the ones already reserved still come,
// carry the current time, and stop with the lease.
func TestLiveScyllaSnowflakeMakesIDsWithoutTheDatabase(t *testing.T) {
	session := liveClusterScylla(t)
	ctx := context.Background()

	start := time.Now().UTC().Truncate(time.Millisecond)
	clock := start
	cfg := defaultScyllaSnowflakeConfig()
	cfg.now = func() time.Time { return clock }
	alloc, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 12}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := alloc.Renew(ctx); err != nil || !ok {
		t.Fatalf("Renew = %v, %v", ok, err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	var prev int64
	for clock.Before(start.Add(cfg.leaseTTL)) {
		v, err := alloc.Next(gone)
		if err != nil {
			t.Fatalf("at %s: %v", clock.Sub(start), err)
		}
		if ms := (v >> 22) + snowflakeEpoch; v <= prev || ms != clock.UnixMilli() {
			t.Fatalf("at %s: id %d carries %d after %d", clock.Sub(start), v, ms, prev)
		}
		prev = v
		clock = clock.Add(500 * time.Millisecond)
	}
	if v, err := alloc.Next(gone); err == nil {
		t.Fatalf("made %d past the lease without renewing it", v)
	}
}

// Many requests and the renewal at once: every ID differs.
func TestLiveScyllaSnowflakeConcurrentWithRenewal(t *testing.T) {
	session := liveClusterScylla(t)
	ctx := context.Background()
	alloc, err := acquireScyllaSnowflake(ctx, session, SnowflakeNodes{Fixed: 13}, defaultScyllaSnowflakeConfig())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[int64]bool{}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				v, err := alloc.Next(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				if seen[v] {
					t.Errorf("duplicate %d", v)
				}
				seen[v] = true
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < 5; i++ {
		if ok, err := alloc.Renew(ctx); err != nil || !ok {
			t.Fatalf("Renew = %v, %v", ok, err)
		}
	}
	wg.Wait()
}
