package cluster

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
)

// These need a real Redis (Lua scripts): CLUSTER_TEST_REDIS=redis://host:port/db, a database
// the test may treat as its own (it refuses one holding anything but its own keys).
const testPrefix = "clustertest:"

func testRedis(t *testing.T) *redis.Client {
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
