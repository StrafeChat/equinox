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

// stallRepo is one replica's view of the shared outbox store: it can stall that replica's
// first read of the queue, and it logs the replica's deletes.
type stallRepo struct {
	*fakeOutboxRepo
	stallList func() // run once, inside the first ListOutbox, after the read
	once      sync.Once
	mu        *sync.Mutex
	deletes   *[]int64
}

func (r *stallRepo) ListOutbox(ctx context.Context, domain string, limit int) ([]OutboxEntry, error) {
	list, err := r.fakeOutboxRepo.ListOutbox(ctx, domain, limit)
	if r.stallList != nil {
		r.once.Do(r.stallList)
	}
	return list, err
}

func (r *stallRepo) DeleteOutbox(ctx context.Context, domain string, seq int64) error {
	r.mu.Lock()
	*r.deletes = append(*r.deletes, seq)
	r.mu.Unlock()
	return r.fakeOutboxRepo.DeleteOutbox(ctx, domain, seq)
}

// A replica that stalls past its lease (here a SIGSTOP-like stall that ignores its deadline)
// and resumes after another replica took the peer over and drained it must not deliver or
// delete anything from what it read before the stall: the peer would see an old relay after
// newer ones. Two places to stall: waiting on a send's reply, and reading the queue. Needs
// CLUSTER_TEST_REDIS.
func TestOutboxStalledOwnerResumesAfterTakeover(t *testing.T) {
	raw := os.Getenv("CLUSTER_TEST_REDIS")
	if raw == "" {
		t.Skip("set CLUSTER_TEST_REDIS=redis://host:port/db to run the replicated outbox test")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()

	for _, stallIn := range []string{"send", "list"} {
		t.Run(stallIn, func(t *testing.T) {
			const prefix = "clustertest:fedstall:"
			const peer = "peer.example"
			const ttl = 600 * time.Millisecond
			clean := func() {
				if ks, _ := rdb.Keys(context.Background(), prefix+"*").Result(); len(ks) > 0 {
					rdb.Del(context.Background(), ks...)
				}
			}
			clean()
			defer clean()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cfg := &config.Config{}
			cfg.Database.Redis.CachePrefix = prefix
			store := newFakeOutboxRepo()
			for i := 0; i < 5; i++ {
				_ = store.PutOutbox(ctx, &OutboxEntry{Domain: peer, Seq: int64(i + 1), Method: http.MethodPost, Path: fmt.Sprintf("/rooms/messages/%03d", i), Body: `{}`}, outboxTTL)
			}

			var mu sync.Mutex
			type delivery struct{ replica, path string }
			var log []delivery
			deletes := map[string]*[]int64{"a": {}, "b": {}}
			stalled := make(chan struct{})
			resume := make(chan struct{})
			stall := func() { close(stalled); <-resume }
			var stallOnce sync.Once

			replica := func(name string) *Service {
				repo := &stallRepo{fakeOutboxRepo: store, mu: &mu, deletes: deletes[name]}
				if name == "a" && stallIn == "list" {
					repo.stallList = stall
				}
				s := &Service{repo: repo, redis: rdb, cfg: cfg, outQueues: map[string]chan func(){}, outboxLeaseTTL: ttl}
				s.deliver = func(_ context.Context, _, _, path string, _ any) error {
					mu.Lock()
					log = append(log, delivery{name, path})
					mu.Unlock()
					// The request reached the peer; the reply is lost in the stall, and the
					// deadline does not fire because the process is not running.
					if name == "a" && stallIn == "send" {
						stallOnce.Do(stall)
					}
					return nil
				}
				return s
			}
			a, b := replica("a"), replica("b")
			a.startOutbox(ctx)
			select {
			case <-stalled:
			case <-time.After(5 * time.Second):
				t.Fatal("replica A never started on the queue")
			}
			b.startOutbox(ctx)
			waitUntil(t, "replica B to take over and drain the queue", func() bool {
				mu.Lock()
				defer mu.Unlock()
				n := 0
				for _, d := range log {
					if d.replica == "b" {
						n++
					}
				}
				return n == 5 && store.pending(peer) == 0
			})
			mu.Lock()
			beforeResume := len(log)
			aDeletesBefore := len(*deletes["a"])
			mu.Unlock()

			close(resume)
			time.Sleep(3 * ttl) // what A does on resuming, it does now

			mu.Lock()
			if got := log[beforeResume:]; len(got) != 0 {
				mu.Unlock()
				t.Fatalf("the stale owner delivered %v after the takeover", got)
			}
			if got := (*deletes["a"])[aDeletesBefore:]; len(got) != 0 {
				mu.Unlock()
				t.Fatalf("the stale owner deleted entries %v after the takeover", got)
			}
			mu.Unlock()

			// Both carry on as equals: new relays still go out once each, after the old ones.
			b.send(peer, http.MethodPost, "/rooms/messages/005", map[string]int{"i": 5})
			a.send(peer, http.MethodPost, "/rooms/messages/006", map[string]int{"i": 6})
			waitUntil(t, "the new relays", func() bool { return store.pending(peer) == 0 })
			time.Sleep(200 * time.Millisecond)

			mu.Lock()
			defer mu.Unlock()
			seen := map[string]bool{}
			last := ""
			for _, d := range log {
				if d.path < last {
					t.Fatalf("the peer got %s (from %s) after %s: %v", d.path, d.replica, last, log)
				}
				last = d.path
				seen[d.path] = true
			}
			if len(seen) != 7 {
				t.Fatalf("the peer got %d distinct relays, want 7: %v", len(seen), log)
			}
			t.Logf("peer saw %v", log)
		})
	}
}
