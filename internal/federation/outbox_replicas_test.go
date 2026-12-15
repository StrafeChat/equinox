package federation

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
)

// Two API replicas share the outbox (one store, one Redis): each peer's entries go out once
// and in order, whichever replica took the write. Needs CLUSTER_TEST_REDIS (see
// internal/cluster), a database the test may treat as its own.
func TestOutboxReplicasDeliverOnceInOrder(t *testing.T) {
	raw := os.Getenv("CLUSTER_TEST_REDIS")
	if raw == "" {
		t.Skip("set CLUSTER_TEST_REDIS=redis://host:port/db to run the replicated outbox test")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "clustertest:fed:"
	rdb := redis.NewClient(opts)
	defer rdb.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clean := func() {
		if ks, _ := rdb.Keys(context.Background(), prefix+"*").Result(); len(ks) > 0 {
			rdb.Del(context.Background(), ks...)
		}
	}
	clean()
	defer clean()

	cfg := &config.Config{}
	cfg.Database.Redis.CachePrefix = prefix
	repo := newFakeOutboxRepo()

	var mu sync.Mutex
	var sent []string
	byReplica := map[string]int{}
	replica := func(name string) *Service {
		s := &Service{repo: repo, redis: rdb, cfg: cfg, outQueues: map[string]chan func(){}}
		s.deliver = func(_ context.Context, domain, _, path string, _ any) error {
			time.Sleep(2 * time.Millisecond) // a send takes a moment, so both workers overlap
			mu.Lock()
			sent = append(sent, domain+path)
			byReplica[name]++
			mu.Unlock()
			return nil
		}
		s.startOutbox(ctx)
		return s
	}
	a, b := replica("a"), replica("b")
	time.Sleep(100 * time.Millisecond) // both subscribed to the wake channel

	const n = 40
	for i := 0; i < n; i++ {
		for _, peer := range []string{"one.example", "two.example"} {
			from := a
			if i%2 == 1 {
				from = b
			}
			from.send(peer, http.MethodPost, fmt.Sprintf("/rooms/messages/%03d", i), map[string]int{"i": i})
		}
	}
	waitUntil(t, "every relay", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sent) >= 2*n && repo.pending("one.example") == 0 && repo.pending("two.example") == 0
	})
	time.Sleep(200 * time.Millisecond) // anything delivered twice would show up by now

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2*n {
		t.Fatalf("%d deliveries for %d relays", len(sent), 2*n)
	}
	for _, peer := range []string{"one.example", "two.example"} {
		next := 0
		for _, s := range sent {
			if !strings.HasPrefix(s, peer) {
				continue
			}
			if want := fmt.Sprintf("%s/rooms/messages/%03d", peer, next); s != want {
				t.Fatalf("%s got %s, want %s", peer, s, want)
			}
			next++
		}
	}
	t.Logf("deliveries per replica: %v", byReplica)
}
