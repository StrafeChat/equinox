package cluster

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scylladb/gocqlx/v3"
)

func liveLeaseScylla(t *testing.T) gocqlx.Session {
	t.Helper()
	session := liveClusterScylla(t)
	for _, stmt := range []string{
		`CREATE TABLE cluster_leases (
			name text PRIMARY KEY,
			owner_token text,
			generation bigint,
			lease_expires_at timestamp,
			updated_at timestamp
		)`,
		`CREATE TABLE federation_nonces (
			domain text,
			nonce text,
			seen_at timestamp,
			PRIMARY KEY (domain, nonce)
		)`,
	} {
		if err := session.ExecStmt(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return session
}

func TestLiveScyllaLeaseExclusivityTakeoverAndFencing(t *testing.T) {
	session := liveLeaseScylla(t)
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Millisecond)
	var wg sync.WaitGroup
	winners := make(chan *Lease, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := NewScyllaLease(session, "federation:outbox:peer.test", 10*time.Second)
			l.now = func() time.Time { return base }
			if ok, err := l.Acquire(ctx); err == nil && ok {
				winners <- l
			}
		}()
	}
	wg.Wait()
	close(winners)
	var got []*Lease
	for w := range winners {
		got = append(got, w)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 lease winner, got %d", len(got))
	}
	a := got[0]
	if a.Generation() != 1 || a.HeldUntil().IsZero() {
		t.Fatalf("unexpected initial lease state: gen=%d until=%v", a.Generation(), a.HeldUntil())
	}

	// Non-holder cannot acquire or release A's lease.
	b := NewScyllaLease(session, "federation:outbox:peer.test", 10*time.Second)
	clockB := base.Add(2 * time.Second)
	b.now = func() time.Time { return clockB }
	if ok, err := b.Acquire(ctx); err != nil || ok {
		t.Fatalf("B took A's live lease: ok=%v err=%v", ok, err)
	}
	b.Release(ctx)

	// A renews cleanly while before expiry.
	clockA := base.Add(5 * time.Second)
	a.now = func() time.Time { return clockA }
	if ok, err := a.Renew(ctx); err != nil || !ok {
		t.Fatalf("A failed continuous renew: ok=%v err=%v", ok, err)
	}
	if !a.HeldUntil().Equal(clockA.Add(10 * time.Second)) {
		t.Fatalf("A HeldUntil = %v, want %v", a.HeldUntil(), clockA.Add(10*time.Second))
	}

	// A stalls past its TTL (clockA = base+20s > HeldUntil base+15s): Renew MUST fail
	// even before anyone else takes over, and HeldUntil clears to zero.
	clockA = base.Add(20 * time.Second)
	if ok, err := a.Renew(ctx); err != nil || ok || !a.HeldUntil().IsZero() {
		t.Fatalf("lapsed A renew should fail closed: ok=%v err=%v until=%v", ok, err, a.HeldUntil())
	}

	// B takes over after expiry: generation increments to 2.
	clockB = base.Add(20 * time.Second)
	if ok, err := b.Acquire(ctx); err != nil || !ok {
		t.Fatalf("B takeover failed: ok=%v err=%v", ok, err)
	}
	if b.Generation() != 2 {
		t.Fatalf("B generation = %d, want 2", b.Generation())
	}

	// Stale A release cannot disturb B's lease.
	a.Release(ctx)
	clockB = base.Add(25 * time.Second)
	if ok, err := b.Renew(ctx); err != nil || !ok {
		t.Fatalf("B damaged by stale A release: ok=%v err=%v", ok, err)
	}

	// Clean release by B allows immediate C acquisition with generation 3.
	b.Release(ctx)
	c := NewScyllaLease(session, "federation:outbox:peer.test", 10*time.Second)
	c.now = func() time.Time { return base.Add(25 * time.Second) }
	if ok, err := c.Acquire(ctx); err != nil || !ok || c.Generation() != 3 {
		t.Fatalf("C immediate re-acquire failed: ok=%v err=%v gen=%d", ok, err, c.Generation())
	}
}

func TestLiveScyllaJobClaimPerRoundAndExpiry(t *testing.T) {
	session := liveLeaseScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if scyllaClaim(ctx, session, "job:orphan-sweep", 10*time.Second, func() time.Time { return now }) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 claim winner in round 1, got %d", wins.Load())
	}

	// Next round after 9s (every * 9/10): exactly 1 winner again.
	nextRound := now.Add(10 * time.Second)
	wins.Store(0)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if scyllaClaim(ctx, session, "job:orphan-sweep", 10*time.Second, func() time.Time { return nextRound }) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 claim winner in round 2, got %d", wins.Load())
	}
}

func TestLiveScyllaFederationNonceReplayProtection(t *testing.T) {
	session := liveLeaseScylla(t)
	ctx := context.Background()

	// 8 concurrent contenders with the same (domain, nonce): exactly 1 accepted, 7 rejected as replays.
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := ClaimFederationNonce(ctx, session, "peer-a.test", "nonce-1", 60*time.Second)
			if err != nil {
				t.Errorf("ClaimFederationNonce error: %v", err)
				return
			}
			if ok {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("expected exactly 1 accepted nonce, got %d", accepted.Load())
	}

	// Same nonce on another domain is accepted (domain-scoped).
	if ok, err := ClaimFederationNonce(ctx, session, "peer-b.test", "nonce-1", 60*time.Second); err != nil || !ok {
		t.Fatalf("different domain rejected: ok=%v err=%v", ok, err)
	}
	// Fresh nonce on same domain is accepted.
	if ok, err := ClaimFederationNonce(ctx, session, "peer-a.test", "nonce-2", 60*time.Second); err != nil || !ok {
		t.Fatalf("fresh nonce rejected: ok=%v err=%v", ok, err)
	}
}
