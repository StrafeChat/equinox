package cluster

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
)

// These need a real Redis (Lua scripts): CLUSTER_TEST_REDIS=redis://host:port/db, a database
// the test may treat as its own (it refuses one holding anything but its own keys).
const testPrefix = "clustertest:"

func testRedis(t testing.TB) *redis.Client {
	t.Helper()
	raw := os.Getenv("CLUSTER_TEST_REDIS")
	if raw == "" {
		t.Skip("set CLUSTER_TEST_REDIS=redis://host:port/db to run the Redis-backed cluster tests")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	ctx := context.Background()
	keys, err := rdb.Keys(ctx, "*").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, testPrefix) {
			t.Skipf("database holds %q - use an empty one", k)
		}
	}
	clean := func() {
		if ks, _ := rdb.Keys(ctx, testPrefix+"*").Result(); len(ks) > 0 {
			rdb.Del(ctx, ks...)
		}
	}
	clean()
	t.Cleanup(func() { clean(); _ = rdb.Close() })
	return rdb
}

func TestClaimOncePerRound(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	if !Claim(ctx, rdb, testPrefix, "job", time.Second) {
		t.Fatal("the first replica to ask was refused the round")
	}
	if Claim(ctx, rdb, testPrefix, "job", time.Second) {
		t.Fatal("a second replica got the same round")
	}
	if !Claim(ctx, rdb, testPrefix, "other", time.Second) {
		t.Fatal("another job's round was refused")
	}
	time.Sleep(time.Second)
	if !Claim(ctx, rdb, testPrefix, "job", time.Second) {
		t.Fatal("the next round was refused")
	}
	if !Claim(ctx, nil, testPrefix, "job", time.Second) {
		t.Fatal("without Redis the only process must run every round")
	}
}

func TestLeaseIsExclusive(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	a := NewLease(rdb, testPrefix, "peer", time.Minute)
	b := NewLease(rdb, testPrefix, "peer", time.Minute)
	if ok, err := a.Acquire(ctx); err != nil || !ok {
		t.Fatalf("A acquire: %v %v", ok, err)
	}
	if ok, _ := a.Acquire(ctx); !ok {
		t.Fatal("the holder could not renew")
	}
	if ok, _ := b.Acquire(ctx); ok {
		t.Fatal("B took a lease A holds")
	}
	b.Release(ctx) // not B's: nothing happens
	if ok, _ := b.Acquire(ctx); ok {
		t.Fatal("B's release freed A's lease")
	}
	a.Release(ctx)
	if ok, _ := b.Acquire(ctx); !ok {
		t.Fatal("B could not take a released lease")
	}
}

// A holder that stalled past the ttl must not be able to carry on as if nothing happened,
// even when the lease is free again by the time it looks: Renew fails on any lapse, and
// HeldUntil never runs past what Redis granted.
func TestLeaseRenewRequiresContinuousOwnership(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	const ttl = 300 * time.Millisecond
	a := NewLease(rdb, testPrefix, "peer", ttl)
	b := NewLease(rdb, testPrefix, "peer", ttl)

	if ok, _ := a.Renew(ctx); ok {
		t.Fatal("renewed a lease never taken")
	}
	before := time.Now()
	if ok, err := a.Acquire(ctx); err != nil || !ok {
		t.Fatalf("A acquire: %v %v", ok, err)
	}
	if u := a.HeldUntil(); u.IsZero() || u.After(time.Now().Add(ttl)) || u.Before(before.Add(ttl)) {
		t.Fatalf("held until %v, acquired between %v and now, ttl %v", u, before, ttl)
	}
	if ok, err := a.Renew(ctx); err != nil || !ok {
		t.Fatalf("A could not renew its own lease: %v %v", ok, err)
	}
	if pttl := rdb.PTTL(ctx, testPrefix+"cluster:lease:peer").Val(); pttl <= 0 || pttl > ttl {
		t.Fatalf("renewed lease has %v left", pttl)
	}

	// A stalls; the lease lapses with nobody taking it. Free again, but not A's to renew.
	time.Sleep(ttl + 100*time.Millisecond)
	if ok, _ := a.Renew(ctx); ok {
		t.Fatal("A renewed a lease that lapsed")
	}
	if !a.HeldUntil().IsZero() {
		t.Fatal("a failed renewal left a HeldUntil")
	}

	// A takes it again, stalls, B takes over and lets go: A still cannot renew.
	if ok, _ := a.Acquire(ctx); !ok {
		t.Fatal("A could not take a free lease")
	}
	time.Sleep(ttl + 100*time.Millisecond)
	if ok, _ := b.Acquire(ctx); !ok {
		t.Fatal("B could not take the lapsed lease")
	}
	if ok, _ := a.Renew(ctx); ok {
		t.Fatal("A renewed a lease B holds")
	}
	b.Release(ctx)
	if ok, _ := a.Renew(ctx); ok {
		t.Fatal("A renewed a lease after B's turn")
	}
	if ok, _ := b.Acquire(ctx); !ok {
		t.Fatal("B could not take the free lease")
	}
	b.Release(ctx)
	if !b.HeldUntil().IsZero() {
		t.Fatal("a released lease kept its HeldUntil")
	}

	solo := NewLease(nil, testPrefix, "peer", ttl)
	if ok, err := solo.Renew(ctx); !ok || err != nil || solo.HeldUntil().IsZero() {
		t.Fatal("without Redis the only process always holds the lease")
	}
}

func TestSnowflakeRangeGivesEachProcessItsOwn(t *testing.T) {
	rdb := testRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := snowflakeWait
	snowflakeWait = 100 * time.Millisecond
	defer func() { snowflakeWait = old }()

	nodes := SnowflakeNodes{Lo: 40, Hi: 42, Ranged: true}
	seen := map[string]bool{}
	var releases []func()
	for i := 0; i < 3; i++ {
		rel, err := InitSnowflake(ctx, rdb, testPrefix, nodes)
		if err != nil {
			t.Fatalf("replica %d: %v", i, err)
		}
		releases = append(releases, rel)
		node := (id.Next() >> 12) & 1023
		key := testPrefix + "cluster:snowflake:" + id.Format(node)
		if seen[key] {
			t.Fatalf("two replicas got node id %d", node)
		}
		seen[key] = true
		if node < 40 || node > 42 {
			t.Fatalf("node id %d is outside the range", node)
		}
	}
	if _, err := InitSnowflake(ctx, rdb, testPrefix, nodes); err == nil {
		t.Fatal("a fourth replica started with every id in the range held")
	}
	releases[0]()
	if _, err := InitSnowflake(ctx, rdb, testPrefix, nodes); err != nil {
		t.Fatalf("a released id was not reusable: %v", err)
	}
}

func TestSnowflakeFixedIDRefusesASecondProcess(t *testing.T) {
	rdb := testRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := snowflakeWait
	snowflakeWait = 100 * time.Millisecond
	defer func() { snowflakeWait = old }()

	nodes := SnowflakeNodes{Fixed: 7}
	rel, err := InitSnowflake(ctx, rdb, testPrefix, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if got := (id.Next() >> 12) & 1023; got != 7 {
		t.Fatalf("generating with node id %d, want 7", got)
	}
	if _, err := InitSnowflake(ctx, rdb, testPrefix, nodes); err == nil {
		t.Fatal("a second process started with the same fixed node id")
	}
	// A graceful stop frees it for the restart at once.
	rel()
	if _, err := InitSnowflake(ctx, rdb, testPrefix, nodes); err != nil {
		t.Fatalf("restart after a graceful stop: %v", err)
	}
	// Without Redis the fixed id is simply used.
	if _, err := InitSnowflake(ctx, nil, testPrefix, nodes); err != nil {
		t.Fatal(err)
	}
	if _, err := InitSnowflake(ctx, nil, testPrefix, SnowflakeNodes{Lo: 1, Hi: 2, Ranged: true}); err == nil {
		t.Fatal("a range was accepted without Redis")
	}
}

func TestParseSnowflakeRange(t *testing.T) {
	for raw, ok := range map[string]bool{"100-131": true, "0-1023": true, "5-5": true, "131-100": false, "0-1024": false, "-1-3": false, "12": false, "a-b": false} {
		_, _, err := ParseSnowflakeRange(raw)
		if (err == nil) != ok {
			t.Errorf("%q: err=%v", raw, err)
		}
	}
}

func TestSnowflakeReservationSurvivesHandoffAndRejectsOldOwner(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	leaseKey := testPrefix + "lease"
	clockKey := testPrefix + "clock"
	allocate := func(owner string) ([]int64, error) {
		return snowflakeNextScript.Run(ctx, rdb, []string{leaseKey, clockKey}, owner, 30000).Int64Slice()
	}
	rdb.Set(ctx, leaseKey, "a", time.Minute)
	// Force the clock ahead of wall time so resetting a process-local sequence would collide.
	ms := time.Now().Add(time.Hour).UnixMilli()
	rdb.HSet(ctx, clockKey, "ms", ms, "seq", 41)
	a, err := allocate("a")
	if err != nil {
		t.Fatal(err)
	}
	rdb.Set(ctx, leaseKey, "b", time.Minute)
	if _, err := allocate("a"); err == nil {
		t.Fatal("old owner reserved after takeover")
	}
	b, err := allocate("b")
	if err != nil {
		t.Fatal(err)
	}
	if a[0] != ms || a[1] != 42 || b[0] != ms || b[1] != 43 {
		t.Fatalf("sequence reset: %v -> %v", a, b)
	}
	rdb.HSet(ctx, clockKey, "ms", ms, "seq", 4095)
	c, err := allocate("b")
	if err != nil {
		t.Fatal(err)
	}
	if c[0] != ms+1 || c[1] != 0 {
		t.Fatalf("overflow: %v", c)
	}
	rdb.Del(ctx, leaseKey)
	if _, err := allocate("b"); err == nil {
		t.Fatal("missing lease allowed an ID")
	}
}

func TestSnowflakeDoesNotStartUnleasedWhenRedisFails(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 10 * time.Millisecond})
	defer rdb.Close()
	if _, err := InitSnowflake(context.Background(), rdb, testPrefix, SnowflakeNodes{Fixed: 7}); err == nil {
		t.Fatal("started without ownership")
	}
}

func TestConcurrentSnowflakeReservationsAreUnique(t *testing.T) {
	rdb := testRedis(t)
	ctx := context.Background()
	leaseKey, clockKey := testPrefix+"lease", testPrefix+"clock"
	rdb.Set(ctx, leaseKey, "owner", time.Minute)
	values := make(chan string, 512)
	errors := make(chan error, 8)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				parts, err := snowflakeNextScript.Run(ctx, rdb, []string{leaseKey, clockKey}, "owner", 30000).Int64Slice()
				if err != nil {
					errors <- err
					return
				}
				values <- fmt.Sprint(parts)
			}
		}()
	}
	wg.Wait()
	close(values)
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for value := range values {
		if seen[value] {
			t.Fatalf("duplicate reservation %s", value)
		}
		seen[value] = true
	}
	if len(seen) != 512 {
		t.Fatalf("reserved %d IDs", len(seen))
	}
}

// Measure the durable production allocator, including the per-ID Redis round trip and
// appendfsync=always. This is ID throughput, not API request or connected-user capacity.
// Run only against a disposable Redis database through CLUSTER_TEST_REDIS.
func BenchmarkSnowflakeReservation(b *testing.B) {
	for _, parallel := range []bool{false, true} {
		name := "serial"
		if parallel {
			name = "parallel"
		}
		b.Run(name, func(b *testing.B) {
			rdb := testRedis(b)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release, err := InitSnowflake(ctx, rdb, testPrefix, SnowflakeNodes{Fixed: 7})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { release(); id.Init(1) }()
			b.ReportAllocs()
			b.ResetTimer()
			if parallel {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						id.Next()
					}
				})
			} else {
				for i := 0; i < b.N; i++ {
					id.Next()
				}
			}
		})
	}
}
