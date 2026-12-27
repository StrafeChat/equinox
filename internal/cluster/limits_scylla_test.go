package cluster

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scylladb/gocqlx/v3"
)

func liveLimitsScylla(t *testing.T) gocqlx.Session {
	t.Helper()
	session := liveClusterScylla(t)
	for _, stmt := range []string{
		`CREATE TABLE auth_ephemeral_state (
			namespace text,
			key text,
			value blob,
			count bigint,
			expires_at timestamp,
			PRIMARY KEY ((namespace, key))
		)`,
		`CREATE TABLE gateway_user_connections (
			user_id bigint,
			node_id text,
			version bigint static,
			conn_count int,
			lease_expires_at timestamp,
			updated_at timestamp,
			PRIMARY KEY (user_id, node_id)
		)`,
	} {
		if err := session.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return session
}

func TestLiveScyllaRateLimiterConcurrentAndWindowReset(t *testing.T) {
	session := liveLimitsScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	rl := NewScyllaRateLimiter(session)
	rl.state.now = func() time.Time { return now }

	const (
		maxAllowed = 4
		totalReqs  = 10
	)
	var allowedCount, deniedCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < totalReqs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, retryAfter, err := rl.Allow(ctx, "auth", "ip:203.0.113.10", maxAllowed, time.Minute)
			if err != nil {
				t.Errorf("Allow err: %v", err)
				return
			}
			if ok {
				allowedCount.Add(1)
			} else {
				if retryAfter <= 0 {
					t.Errorf("expected positive retryAfter on denial, got %v", retryAfter)
				}
				deniedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowedCount.Load() != maxAllowed || deniedCount.Load() != totalReqs-maxAllowed {
		t.Fatalf("allowed=%d denied=%d want %d/%d", allowedCount.Load(), deniedCount.Load(), maxAllowed, totalReqs-maxAllowed)
	}

	// After window expiry, the bucket resets cleanly.
	rl.state.now = func() time.Time { return now.Add(61 * time.Second) }
	ok, _, err := rl.Allow(ctx, "auth", "ip:203.0.113.10", maxAllowed, time.Minute)
	if err != nil || !ok {
		t.Fatalf("post-window Allow: ok=%v err=%v", ok, err)
	}
}

func TestLiveScyllaConnCapCrossNodeConcurrentAndExpiry(t *testing.T) {
	session := liveLimitsScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	capStore := NewScyllaConnCap(session)
	capStore.now = func() time.Time { return now }

	const (
		userID   = int64(9001)
		maxConns = 5
	)
	nodes := []string{"dallas-gw-1", "germany-gw-1"}

	// 10 concurrent acquires split across Dallas and Germany must admit exactly 5 total.
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		node := nodes[i%len(nodes)]
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			ok, err := capStore.Acquire(ctx, userID, n, maxConns, 30*time.Second)
			if err != nil {
				t.Errorf("Acquire(%s) err: %v", n, err)
				return
			}
			if ok {
				admitted.Add(1)
			}
		}(node)
	}
	wg.Wait()
	if admitted.Load() != maxConns {
		t.Fatalf("admitted=%d want %d", admitted.Load(), maxConns)
	}

	// Next acquire on either node must be refused.
	for _, n := range nodes {
		if ok, err := capStore.Acquire(ctx, userID, n, maxConns, 30*time.Second); err != nil || ok {
			t.Fatalf("at-cap Acquire(%s): ok=%v err=%v", n, ok, err)
		}
	}

	// Which node won how many of those was up to the race. From here on someone else, with
	// three connections on Dallas and two on Germany.
	const settledUser = userID + 100
	for i := range maxConns {
		if ok, err := capStore.Acquire(ctx, settledUser, nodes[i%len(nodes)], maxConns, 30*time.Second); err != nil || !ok {
			t.Fatalf("Acquire(%s) #%d: ok=%v err=%v", nodes[i%len(nodes)], i, ok, err)
		}
	}

	// Releasing 1 slot on Dallas frees exactly 1 slot for Germany.
	if err := capStore.Release(ctx, settledUser, "dallas-gw-1"); err != nil {
		t.Fatalf("Release dallas: %v", err)
	}
	if ok, err := capStore.Acquire(ctx, settledUser, "germany-gw-1", maxConns, 30*time.Second); err != nil || !ok {
		t.Fatalf("post-release Acquire germany: ok=%v err=%v", ok, err)
	}
	if ok, err := capStore.Acquire(ctx, settledUser, "dallas-gw-1", maxConns, 30*time.Second); err != nil || ok {
		t.Fatalf("back-at-cap Acquire dallas: ok=%v err=%v", ok, err)
	}

	// Each region sees the other's connections, never its own.
	for _, n := range nodes {
		if held, err := capStore.HeldElsewhere(ctx, settledUser, n); err != nil || !held {
			t.Fatalf("HeldElsewhere(%s) = %v, %v", n, held, err)
		}
	}
	if held, err := capStore.HeldElsewhere(ctx, settledUser+1, nodes[0]); err != nil || held {
		t.Fatalf("HeldElsewhere for a user nobody holds = %v, %v", held, err)
	}

	// Renew Germany at +20s, let Dallas expire at +31s (simulating Dallas crash):
	// Dallas's slots are freed while Germany's renewed slots stay counted.
	capStore.now = func() time.Time { return now.Add(20 * time.Second) }
	if err := capStore.Renew(ctx, settledUser, "germany-gw-1", 30*time.Second); err != nil {
		t.Fatalf("Renew germany: %v", err)
	}
	capStore.now = func() time.Time { return now.Add(31 * time.Second) }
	if ok, err := capStore.Acquire(ctx, settledUser, "germany-gw-1", maxConns, 30*time.Second); err != nil || !ok {
		t.Fatalf("after Dallas lease expiry, Germany should reclaim freed slot: ok=%v err=%v", ok, err)
	}
}
