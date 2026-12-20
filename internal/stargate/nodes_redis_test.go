package stargate

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Several gateway nodes sharing one Redis (STARGATE_TEST_REDIS, as the activity store's
// tests): presence decided across all of them, the connection cap summed over them, and a
// dead node's users and activities reaped by whoever notices.

func testNode(t *testing.T, acts bool) (*NodeRegistry, *RedisActivityStore) {
	t.Helper()
	rdb := activityTestRedis(t)
	var store *RedisActivityStore
	if acts {
		store = NewActivityStore(rdb, activityTestPrefix)
	}
	r := NewNodeRegistry(rdb, activityTestPrefix, store)
	r.onlineKey = activityTestPrefix + "presence:online"
	if _, err := r.heartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r, store
}

// sibling is another node on the same Redis.
func sibling(t *testing.T, r *NodeRegistry, acts bool) (*NodeRegistry, *RedisActivityStore) {
	t.Helper()
	var store *RedisActivityStore
	if acts {
		store = NewActivityStore(r.rdb, activityTestPrefix)
	}
	s := NewNodeRegistry(r.rdb, activityTestPrefix, store)
	s.onlineKey = r.onlineKey
	if _, err := s.heartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, store
}

// kill makes a node look crashed: its heartbeat key is gone.
func kill(t *testing.T, r *NodeRegistry) {
	t.Helper()
	node, _ := r.current()
	r.rdb.Del(context.Background(), r.key(node, "alive"))
}

type hookLog struct {
	mu       sync.Mutex
	offline  []int64
	back     []int64
	activity []int64
}

func (l *hookLog) hooks(local func() map[int64]int) NodeHooks {
	rec := func(dst *[]int64) func(context.Context, int64) {
		return func(_ context.Context, uid int64) {
			l.mu.Lock()
			*dst = append(*dst, uid)
			l.mu.Unlock()
		}
	}
	return NodeHooks{Local: local, WentOffline: rec(&l.offline), CameBack: rec(&l.back), ActivityGone: rec(&l.activity)}
}

func sorted(ids []int64) []int64 {
	out := append([]int64(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func sameIDs(a, b []int64) bool {
	a, b = sorted(a), sorted(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNodesPresenceSpansGateways(t *testing.T) {
	ctx := context.Background()
	a, _ := testNode(t, false)
	b, _ := sibling(t, a, false)

	first, err := a.Join(ctx, 7)
	if err != nil || !first {
		t.Fatalf("first join on A: first=%v err=%v", first, err)
	}
	// The same user's phone lands on B: already online, nothing to announce.
	if first, _ := b.Join(ctx, 7); first {
		t.Fatal("a second gateway announced a user already online")
	}
	// A lets go of them: B still holds them, so they stay online.
	if last, _ := a.Leave(ctx, 7); last {
		t.Fatal("leaving one gateway took a user offline while another holds them")
	}
	if on, _ := a.Online(ctx, 7); !on {
		t.Fatal("user dropped from the online set while B holds them")
	}
	if last, _ := b.Leave(ctx, 7); !last {
		t.Fatal("the last gateway's leave did not take the user offline")
	}
	if on, _ := a.Online(ctx, 7); on {
		t.Fatal("user still in the online set after every gateway let go")
	}
}

func TestNodesConnectionCapSpansGateways(t *testing.T) {
	ctx := context.Background()
	a, _ := testNode(t, false)
	b, _ := sibling(t, a, false)

	for i := 0; i < 2; i++ {
		if ok, err := a.AcquireConn(ctx, 9, 3); err != nil || !ok {
			t.Fatalf("slot %d on A: ok=%v err=%v", i, ok, err)
		}
	}
	if ok, _ := b.AcquireConn(ctx, 9, 3); !ok {
		t.Fatal("third slot refused on B")
	}
	if ok, _ := b.AcquireConn(ctx, 9, 3); ok {
		t.Fatal("a fourth socket over the cap was let in by another gateway")
	}
	a.ReleaseConn(ctx, 9)
	if ok, _ := b.AcquireConn(ctx, 9, 3); !ok {
		t.Fatal("a released slot was not reusable on another gateway")
	}
	// A dead node's sockets are gone; they must not hold slots while it waits to be reaped.
	kill(t, a)
	if ok, _ := b.AcquireConn(ctx, 9, 3); !ok {
		t.Fatal("a dead gateway's sockets still counted against the cap")
	}
	// Releasing more than was taken never goes below zero.
	c, _ := sibling(t, a, false)
	c.ReleaseConn(ctx, 9)
	node, _ := c.current()
	if v := c.rdb.HGet(ctx, c.key(node, "conns"), "9").Val(); v != "" {
		t.Fatalf("release without a slot left %q", v)
	}
}

func TestNodesReapCrashedGateway(t *testing.T) {
	ctx := context.Background()
	a, actsA := testNode(t, true)
	b, _ := sibling(t, a, true)

	// 1 only on A; 2 on A and B; 3 only on B.
	for _, uid := range []int64{1, 2} {
		_, _ = a.Join(ctx, uid)
	}
	for _, uid := range []int64{2, 3} {
		_, _ = b.Join(ctx, uid)
	}
	// User 2 is playing something on a socket A served.
	if _, err := actsA.SetConn(ctx, 2, 555, auth.Activity{Type: "playing", Name: "Factorio"}, 1000); err != nil {
		t.Fatal(err)
	}
	_, _ = a.AcquireConn(ctx, 1, 25)

	var log hookLog
	// A still alive: nothing is reaped.
	b.Reap(ctx, log.hooks(nil))
	if len(log.offline) != 0 {
		t.Fatalf("reaped a live node: %v", log.offline)
	}

	kill(t, a)
	b.Reap(ctx, log.hooks(nil))
	if !sameIDs(log.offline, []int64{1}) {
		t.Fatalf("went offline %v, want [1] (2 is still on B)", log.offline)
	}
	if !sameIDs(log.activity, []int64{2}) {
		t.Fatalf("activity changed for %v, want [2]", log.activity)
	}
	got, _ := actsA.Effective(ctx, []int64{2})
	if len(got[2]) != 0 {
		t.Fatalf("the dead node's activity survived: %+v", got[2])
	}
	for _, uid := range []int64{2, 3} {
		if on, _ := b.Online(ctx, uid); !on {
			t.Fatalf("user %d dropped while B holds them", uid)
		}
	}
	node, _ := a.current()
	for _, k := range []string{"users", "conns", "acts", "alive"} {
		if n := a.rdb.Exists(ctx, a.key(node, k)).Val(); n != 0 {
			t.Errorf("dead node's %s key survived the reap", k)
		}
	}
	if a.rdb.SIsMember(ctx, b.nodesKey(), node).Val() || a.rdb.SIsMember(ctx, b.deadKey(), node).Val() {
		t.Error("dead node still listed")
	}
	// A second reaper finds nothing left to do.
	var again hookLog
	b.Reap(ctx, again.hooks(nil))
	if len(again.offline)+len(again.activity) != 0 {
		t.Fatalf("a second reap reported %v / %v", again.offline, again.activity)
	}
}

func TestNodesReapIsShared(t *testing.T) {
	ctx := context.Background()
	a, _ := testNode(t, false)
	b, _ := sibling(t, a, false)
	c, _ := sibling(t, a, false)
	var want []int64
	for i := int64(1); i <= 1200; i++ { // more than one drain batch
		_, _ = a.Join(ctx, i)
		want = append(want, i)
	}
	kill(t, a)

	var lb, lc hookLog
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); b.Reap(ctx, lb.hooks(nil)) }()
	go func() { defer wg.Done(); c.Reap(ctx, lc.hooks(nil)) }()
	wg.Wait()
	// Each user is reported offline exactly once between the two reapers.
	all := append(append([]int64(nil), lb.offline...), lc.offline...)
	if !sameIDs(all, want) {
		t.Fatalf("reapers reported %d users offline, want %d once each", len(all), len(want))
	}
}

func TestNodesReregisterAfterBeingReaped(t *testing.T) {
	ctx := context.Background()
	a, _ := testNode(t, false)
	b, _ := sibling(t, a, false)
	_, _ = a.Join(ctx, 4)
	_, _ = a.Join(ctx, 5)
	_, _ = b.Join(ctx, 5)
	old := a.Node()

	// A stalled past its TTL and B reaped it, though A's sockets are still open.
	kill(t, a)
	var lb hookLog
	b.Reap(ctx, lb.hooks(nil))
	if !sameIDs(lb.offline, []int64{4}) {
		t.Fatalf("reap took %v offline, want [4]", lb.offline)
	}

	var la hookLog
	local := func() map[int64]int { return map[int64]int{4: 2, 5: 0} }
	a.beat(ctx, la.hooks(local))
	if a.Node() == old {
		t.Fatal("a reaped node kept its old id")
	}
	if !sameIDs(la.back, []int64{4}) {
		t.Fatalf("came back %v, want [4] (5 never left the online set)", la.back)
	}
	for _, uid := range []int64{4, 5} {
		if on, _ := a.Online(ctx, uid); !on {
			t.Fatalf("user %d not online after re-registering", uid)
		}
	}
	node, _ := a.current()
	if v := a.rdb.HGet(ctx, a.key(node, "conns"), "4").Val(); v != "2" {
		t.Fatalf("re-registered slots %q, want 2", v)
	}
	// An ordinary beat afterwards changes nothing.
	a.beat(ctx, la.hooks(local))
	if a.Node() != node {
		t.Fatal("a healthy beat changed the node id")
	}
}

func TestNodesPruneOrphans(t *testing.T) {
	ctx := context.Background()
	a, _ := testNode(t, false)
	_, _ = a.Join(ctx, 10)
	// 11 and 12 were put there by a gateway from before the registry.
	a.rdb.SAdd(ctx, a.onlineKey, id.Format(11), id.Format(12))

	var log hookLog
	a.Prune(ctx, log.hooks(nil))
	if !sameIDs(log.offline, []int64{11, 12}) {
		t.Fatalf("pruned %v, want [11 12]", log.offline)
	}
	if on, _ := a.Online(ctx, 10); !on {
		t.Fatal("prune dropped a user a node holds")
	}
}

func TestNodesActivityEntriesFollowTheirNode(t *testing.T) {
	ctx := context.Background()
	a, acts := testNode(t, true)
	mc := auth.Activity{Type: "playing", Name: "Minecraft"}
	if _, err := acts.SetConn(ctx, 3, 31, mc, 1000); err != nil {
		t.Fatal(err)
	}
	node, _ := a.current()
	if !a.rdb.SIsMember(ctx, a.key(node, "acts"), "3:31").Val() {
		t.Fatal("a connection's entry is not listed under its node")
	}
	if _, err := acts.ClearConn(ctx, 3, 31, ""); err != nil {
		t.Fatal(err)
	}
	if a.rdb.SCard(ctx, a.key(node, "acts")).Val() != 0 {
		t.Fatal("a cleared entry stayed listed under its node")
	}
	// The API's store writes no connection entries and lists nothing under any node.
	api := NewActivityStore(a.rdb, activityTestPrefix)
	if _, err := api.SetFederated(ctx, 3, "playing", &mc, 2000); err != nil {
		t.Fatal(err)
	}
	if keys := a.rdb.Keys(ctx, activityTestPrefix+"presence:node::acts").Val(); len(keys) != 0 {
		t.Fatalf("an entry was listed under an empty node: %v", keys)
	}
}

func TestNodesShutdownLapses(t *testing.T) {
	ctx := context.Background()
	a, _ := testNode(t, false)
	_, _ = a.AcquireConn(ctx, 8, 25)
	a.Shutdown(ctx, 2*time.Second)
	node, _ := a.current()
	if a.rdb.Exists(ctx, a.key(node, "conns")).Val() != 0 {
		t.Fatal("a stopped node kept its connection slots")
	}
	if ttl := a.rdb.TTL(ctx, a.key(node, "alive")).Val(); ttl <= 0 || ttl > 2*time.Second {
		t.Fatalf("a stopped node's heartbeat expires in %v", ttl)
	}
}
