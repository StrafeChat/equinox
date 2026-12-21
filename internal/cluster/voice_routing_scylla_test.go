package cluster

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/scylladb/gocqlx/v3"
)

func liveVoiceRoutingScylla(t *testing.T) gocqlx.Session {
	t.Helper()
	session := liveClusterScylla(t)
	if err := session.ExecStmt(`CREATE TABLE voice_room_routes (
		room_id bigint PRIMARY KEY,
		region text,
		generation bigint,
		assigned_at timestamp,
		updated_at timestamp
	)`); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestLiveScyllaVoiceRouterConcurrentPlacement(t *testing.T) {
	session := liveVoiceRoutingScylla(t)
	ctx := context.Background()
	router := NewScyllaVoiceRouter(session)

	const roomID = int64(55501)
	regions := []string{"dallas", "germany"}

	var creators atomic.Int32
	results := make(chan *VoiceRoomRoute, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		reg := regions[i%len(regions)]
		wg.Add(1)
		go func(pref string) {
			defer wg.Done()
			route, created, err := router.AssignOrGet(ctx, roomID, pref)
			if err != nil {
				t.Errorf("AssignOrGet(%s): %v", pref, err)
				return
			}
			if created {
				creators.Add(1)
			}
			results <- route
		}(reg)
	}
	wg.Wait()
	close(results)

	if creators.Load() != 1 {
		t.Fatalf("expected exactly 1 route creator, got %d", creators.Load())
	}
	var winnerRegion string
	count := 0
	for r := range results {
		count++
		if r == nil || r.Region == "" || r.Generation != 1 {
			t.Fatalf("unexpected route: %+v", r)
		}
		if winnerRegion == "" {
			winnerRegion = r.Region
		} else if r.Region != winnerRegion {
			t.Fatalf("split-brain voice placement: saw %q and %q", winnerRegion, r.Region)
		}
	}
	if count != 8 {
		t.Fatalf("expected 8 results, got %d", count)
	}
}

func TestLiveScyllaVoiceRouterFailoverAndReleaseFencing(t *testing.T) {
	session := liveVoiceRoutingScylla(t)
	ctx := context.Background()
	router := NewScyllaVoiceRouter(session)

	const roomID = int64(55502)
	route, created, err := router.AssignOrGet(ctx, roomID, "dallas")
	if err != nil || !created || route.Region != "dallas" || route.Generation != 1 {
		t.Fatalf("initial AssignOrGet: route=%+v created=%v err=%v", route, created, err)
	}

	// Failover from generation 1 -> 2 to germany succeeds.
	next, moved, err := router.Failover(ctx, roomID, 1, "germany")
	if err != nil || !moved || next.Region != "germany" || next.Generation != 2 {
		t.Fatalf("Failover 1->2: route=%+v moved=%v err=%v", next, moved, err)
	}

	// Stale generation 1 failover is refused and returns current generation 2.
	cur, moved, err := router.Failover(ctx, roomID, 1, "dallas")
	if err != nil || moved || cur == nil || cur.Region != "germany" || cur.Generation != 2 {
		t.Fatalf("stale Failover: route=%+v moved=%v err=%v", cur, moved, err)
	}

	// Stale generation 1 Release is refused.
	if released, err := router.Release(ctx, roomID, 1); err != nil || released {
		t.Fatalf("stale Release: released=%v err=%v", released, err)
	}

	// Current generation 2 Release succeeds and clears the route.
	if released, err := router.Release(ctx, roomID, 2); err != nil || !released {
		t.Fatalf("gen-2 Release: released=%v err=%v", released, err)
	}
	if got, err := router.Get(ctx, roomID); err != nil || got != nil {
		t.Fatalf("post-Release Get: got=%+v err=%v", got, err)
	}

	// Next call can be freshly placed in germany at generation 1.
	fresh, created, err := router.AssignOrGet(ctx, roomID, "germany")
	if err != nil || !created || fresh.Region != "germany" || fresh.Generation != 1 {
		t.Fatalf("fresh AssignOrGet: route=%+v created=%v err=%v", fresh, created, err)
	}
}
