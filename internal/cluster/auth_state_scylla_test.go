package cluster

import (
	"bytes"
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scylladb/gocqlx/v3"
)

func liveAuthStateScylla(t *testing.T) gocqlx.Session {
	t.Helper()
	session := liveClusterScylla(t)
	if err := session.ExecStmt(`CREATE TABLE auth_ephemeral_state (
		namespace text,
		key text,
		value blob,
		count bigint,
		expires_at timestamp,
		PRIMARY KEY ((namespace, key))
	)`); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestLiveScyllaAuthStatePutGetDelAndExpiry(t *testing.T) {
	session := liveAuthStateScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	st := NewScyllaAuthState(session)
	st.now = func() time.Time { return now }

	if err := st.Put(ctx, "sso", "state:abc", []byte("payload-1"), 10*time.Second); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, ok, err := st.Get(ctx, "sso", "state:abc")
	if err != nil || !ok || !bytes.Equal(got, []byte("payload-1")) {
		t.Fatalf("Get: got=%q ok=%v err=%v", got, ok, err)
	}

	// Explicit expiry check refuses entries past expires_at even before TTL GC.
	st.now = func() time.Time { return now.Add(11 * time.Second) }
	got, ok, err = st.Get(ctx, "sso", "state:abc")
	if err != nil || ok || got != nil {
		t.Fatalf("expired Get: got=%q ok=%v err=%v", got, ok, err)
	}

	// Del removes a live key.
	st.now = func() time.Time { return now }
	if err := st.Put(ctx, "mfa:pending", "tok1", []byte("u1"), 60*time.Second); err != nil {
		t.Fatalf("Put tok1: %v", err)
	}
	if err := st.Del(ctx, "mfa:pending", "tok1"); err != nil {
		t.Fatalf("Del tok1: %v", err)
	}
	if _, ok, err := st.Get(ctx, "mfa:pending", "tok1"); err != nil || ok {
		t.Fatalf("after Del: ok=%v err=%v", ok, err)
	}
}

func TestLiveScyllaAuthStateTakeConcurrentSingleUse(t *testing.T) {
	session := liveAuthStateScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	st := NewScyllaAuthState(session)
	st.now = func() time.Time { return now }

	want := []byte("single-use-secret")
	if err := st.Put(ctx, "sso", "stepup:xyz", want, 60*time.Second); err != nil {
		t.Fatalf("Put: %v", err)
	}

	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, ok, err := st.Take(ctx, "sso", "stepup:xyz")
			if err != nil {
				t.Errorf("Take err: %v", err)
				return
			}
			if ok {
				if !bytes.Equal(got, want) {
					t.Errorf("Take payload=%q want=%q", got, want)
				}
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 Take winner, got %d", wins.Load())
	}

	// Replay must fail.
	if got, ok, err := st.Take(ctx, "sso", "stepup:xyz"); err != nil || ok || got != nil {
		t.Fatalf("replay Take: got=%q ok=%v err=%v", got, ok, err)
	}

	// Expired Take must fail.
	if err := st.Put(ctx, "email:reset", "tok2", []byte("u2"), 5*time.Second); err != nil {
		t.Fatalf("Put tok2: %v", err)
	}
	st.now = func() time.Time { return now.Add(6 * time.Second) }
	if got, ok, err := st.Take(ctx, "email:reset", "tok2"); err != nil || ok || got != nil {
		t.Fatalf("expired Take: got=%q ok=%v err=%v", got, ok, err)
	}
}

func TestLiveScyllaAuthStateClaimOnceConcurrentAndExpiredTakeover(t *testing.T) {
	session := liveAuthStateScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	st := NewScyllaAuthState(session)
	st.now = func() time.Time { return now }

	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.ClaimOnce(ctx, "mfa:totp:used", "42:1000", 30*time.Second)
			if err != nil {
				t.Errorf("ClaimOnce err: %v", err)
				return
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 ClaimOnce winner, got %d", wins.Load())
	}

	// Immediate replay is rejected.
	if ok, err := st.ClaimOnce(ctx, "mfa:totp:used", "42:1000", 30*time.Second); err != nil || ok {
		t.Fatalf("live replay ClaimOnce: ok=%v err=%v", ok, err)
	}

	// Once explicit expiry has passed (even before Scylla TTL GC), a fresh claim succeeds once.
	st.now = func() time.Time { return now.Add(31 * time.Second) }
	wins.Store(0)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.ClaimOnce(ctx, "mfa:totp:used", "42:1000", 30*time.Second)
			if err != nil {
				t.Errorf("expired takeover ClaimOnce err: %v", err)
				return
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 expired takeover ClaimOnce winner, got %d", wins.Load())
	}
}

func TestLiveScyllaAuthStateIncrConcurrentAndExpiryReset(t *testing.T) {
	session := liveAuthStateScylla(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	st := NewScyllaAuthState(session)
	st.now = func() time.Time { return now }

	const nWorkers = 6
	results := make(chan int64, nWorkers)
	var wg sync.WaitGroup
	for i := 0; i < nWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := st.Incr(ctx, "mfa:attempts", "hash-1", 60*time.Second)
			if err != nil {
				t.Errorf("Incr err: %v", err)
				return
			}
			results <- v
		}()
	}
	wg.Wait()
	close(results)

	var got []int
	for v := range results {
		got = append(got, int(v))
	}
	sort.Ints(got)
	if len(got) != nWorkers {
		t.Fatalf("expected %d results, got %v", nWorkers, got)
	}
	// Under heavy concurrent Paxos LWT contention, a preempted proposal may commit
	// and force a retry (over-counting by 1), which is strictly fail-safe for attempt
	// and rate limits; it must NEVER under-count or hand two callers the same slot.
	for i, v := range got {
		if v < i+1 {
			t.Fatalf("under-counted slot %d: got %v", i, got)
		}
		if i > 0 && v <= got[i-1] {
			t.Fatalf("duplicate or non-monotonic slot: got %v", got)
		}
	}

	// After expiry, counter resets cleanly to 1.
	st.now = func() time.Time { return now.Add(61 * time.Second) }
	v, err := st.Incr(ctx, "mfa:attempts", "hash-1", 60*time.Second)
	if err != nil || v != 1 {
		t.Fatalf("post-expiry Incr: v=%d err=%v", v, err)
	}
}
