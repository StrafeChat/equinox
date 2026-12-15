package federation

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"
)

// fakeLease is a peer lease the test can take away, as another replica would after this
// one stalled past the ttl. Like cluster.Lease, a lease that was lost does not renew.
type fakeLease struct {
	mu       sync.Mutex
	ttl      time.Duration
	held     bool
	taken    bool  // another replica holds it: Acquire fails until given back
	renewErr error // Redis cannot answer a renewal
	until    time.Time
}

func (l *fakeLease) Acquire(context.Context) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.taken {
		l.held, l.until = false, time.Time{}
		return false, nil
	}
	l.held, l.until = true, time.Now().Add(l.ttl)
	return true, nil
}

func (l *fakeLease) Renew(context.Context) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.renewErr != nil {
		l.until = time.Time{}
		return false, l.renewErr
	}
	if !l.held || l.taken {
		l.held, l.until = false, time.Time{}
		return false, nil
	}
	l.until = time.Now().Add(l.ttl)
	return true, nil
}

func (l *fakeLease) HeldUntil() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.until
}

func (l *fakeLease) Release(context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held, l.until = false, time.Time{}
}

// takeOver is another replica taking the peer while this one was stalled.
func (l *fakeLease) takeOver() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taken, l.held, l.until = true, false, time.Time{}
}

func (l *fakeLease) giveBack() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taken = false
}

// listHookRepo runs a hook (a stall, a takeover) whenever the worker lists the queue.
type listHookRepo struct {
	*fakeOutboxRepo
	onList func()
}

func (r *listHookRepo) ListOutbox(ctx context.Context, domain string, limit int) ([]OutboxEntry, error) {
	list, err := r.fakeOutboxRepo.ListOutbox(ctx, domain, limit)
	if r.onList != nil {
		r.onList()
	}
	return list, err
}

func putEntries(t *testing.T, repo *fakeOutboxRepo, domain string, paths ...string) {
	t.Helper()
	for i, p := range paths {
		if err := repo.PutOutbox(context.Background(), &OutboxEntry{Domain: domain, Seq: int64(i + 1), Method: http.MethodPost, Path: p, Body: `{}`}, outboxTTL); err != nil {
			t.Fatal(err)
		}
	}
}

func fencedService(repo Repository, lease *fakeLease, deliver func(context.Context, string, string, string, any) error) *Service {
	s := &Service{repo: repo, outQueues: map[string]chan func(){}}
	s.deliver = deliver
	s.outboxLeaseTTL = lease.ttl
	s.outboxLeaseFor = func(string) outboxLease { return lease }
	return s
}

// A worker that loses the peer in the middle of a send (it stalled past the lease and another
// replica took over) neither deletes the entry it sent nor sends the rest of its batch: the new
// owner may have sent them already, and anything this worker sent now could land after it.
func TestOutboxStopsActingWhenLeaseLostDuringSend(t *testing.T) {
	repo := newFakeOutboxRepo()
	putEntries(t, repo, "peer.example", "/a", "/b", "/c", "/d")
	lease := &fakeLease{ttl: 600 * time.Millisecond}
	rec := &recorder{}
	s := fencedService(repo, lease, func(ctx context.Context, domain, method, path string, body any) error {
		if path == "/b" && len(rec.paths()) == 1 {
			lease.takeOver() // the reply comes back after the lease went elsewhere
		}
		return rec.deliver(ctx, domain, method, path, body)
	})
	s.startOutbox(context.Background())

	waitUntil(t, "the first two sends", func() bool { return len(rec.paths()) == 2 })
	time.Sleep(3 * lease.ttl) // the worker keeps trying for the lease and must not get it
	if got := rec.paths(); !reflect.DeepEqual(got, []string{"/a", "/b"}) {
		t.Fatalf("a worker that lost the lease went on sending: %v", got)
	}
	if n := repo.pending("peer.example"); n != 3 {
		t.Fatalf("%d entries left, want /b /c /d: a worker that lost the lease deleted what it sent", n)
	}

	// The other replica let go: this worker reads the queue again and goes on from its head.
	lease.giveBack()
	s.wakeLocal("peer.example")
	waitUntil(t, "the rest", func() bool { return repo.pending("peer.example") == 0 })
	if got := rec.paths(); !reflect.DeepEqual(got, []string{"/a", "/b", "/b", "/c", "/d"}) {
		t.Fatalf("delivered %v, want /b repeated and nothing out of order", got)
	}
}

// A stall while listing the queue is a stall like any other: the first entry of the batch is
// not sent on a lease that lapsed meanwhile.
func TestOutboxDoesNotSendBatchReadBeforeTakeover(t *testing.T) {
	base := newFakeOutboxRepo()
	putEntries(t, base, "peer.example", "/a", "/b")
	lease := &fakeLease{ttl: 600 * time.Millisecond}
	var once sync.Once
	repo := &listHookRepo{fakeOutboxRepo: base, onList: func() { once.Do(lease.takeOver) }}
	rec := &recorder{}
	s := fencedService(repo, lease, rec.deliver)
	s.startOutbox(context.Background())

	time.Sleep(3 * lease.ttl)
	if got := rec.paths(); len(got) != 0 {
		t.Fatalf("sent %v from a batch read before the lease was lost", got)
	}
	lease.giveBack()
	s.wakeLocal("peer.example")
	waitUntil(t, "the queue", func() bool { return base.pending("peer.example") == 0 })
	if got := rec.paths(); !reflect.DeepEqual(got, []string{"/a", "/b"}) {
		t.Fatalf("delivered %v", got)
	}
}

// Ownership that cannot be confirmed is not ownership: with Redis unable to answer, nothing
// is sent or deleted, and the queue goes out once it can.
func TestOutboxWaitsWhileLeaseCannotBeRenewed(t *testing.T) {
	repo := newFakeOutboxRepo()
	putEntries(t, repo, "peer.example", "/a")
	lease := &fakeLease{ttl: 600 * time.Millisecond, renewErr: errors.New("redis: connection refused")}
	rec := &recorder{}
	s := fencedService(repo, lease, rec.deliver)
	s.startOutbox(context.Background())

	time.Sleep(3 * lease.ttl)
	if got := rec.paths(); len(got) != 0 || repo.pending("peer.example") != 1 {
		t.Fatalf("sent %v with the lease unconfirmed", got)
	}
	lease.mu.Lock()
	lease.renewErr = nil
	lease.mu.Unlock()
	s.wakeLocal("peer.example")
	waitUntil(t, "the queue", func() bool { return repo.pending("peer.example") == 0 })
}

// A send is cut off before the lease could go to another replica, so a hung request does
// not run on into the next owner's turn.
func TestOutboxSendEndsBeforeLease(t *testing.T) {
	repo := newFakeOutboxRepo()
	putEntries(t, repo, "peer.example", "/a")
	lease := &fakeLease{ttl: 600 * time.Millisecond}
	type seen struct{ deadline, heldUntil time.Time }
	got := make(chan seen, 1)
	s := fencedService(repo, lease, func(ctx context.Context, _, _, _ string, _ any) error {
		d, _ := ctx.Deadline()
		select {
		case got <- seen{d, lease.HeldUntil()}:
		default:
		}
		<-ctx.Done() // the peer never answers
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.startOutbox(ctx)
	select {
	case g := <-got:
		if g.deadline.IsZero() || g.deadline.After(g.heldUntil.Add(-lease.ttl/6)) {
			t.Fatalf("send deadline %v, lease held until %v: the send may outlive the lease", g.deadline, g.heldUntil)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was sent")
	}
}

func TestSendDeadline(t *testing.T) {
	now := time.Unix(1000, 0)
	cases := []struct {
		heldUntil time.Time
		ttl       time.Duration
		want      time.Time
		ok        bool
	}{
		// A fresh one-minute lease: the send timeout comes first.
		{now.Add(time.Minute), time.Minute, now.Add(outboxSendTimeout), true},
		// A renewal that took 25 s: the lease margin comes first.
		{now.Add(35 * time.Second), time.Minute, now.Add(25 * time.Second), true},
		// Too little left to send anything.
		{now.Add(10 * time.Second), time.Minute, now, false},
		{time.Time{}, time.Minute, time.Time{}.Add(-10 * time.Second), false},
	}
	for i, c := range cases {
		got, ok := sendDeadline(now, c.heldUntil, c.ttl)
		if ok != c.ok || (c.ok && !got.Equal(c.want)) {
			t.Errorf("case %d: sendDeadline = %v %v, want %v %v", i, got, ok, c.want, c.ok)
		}
	}
}
