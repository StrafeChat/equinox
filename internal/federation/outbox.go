package federation

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// A relay is made durable before it is sent: it is written to federation_outbox and
// delivered by that peer's worker, which retries with backoff until the peer takes it,
// refuses it for good, or the entry expires. A peer's entries go out one at a time in
// order, so a message never overtakes the room announce it depends on, and a peer that
// was down gets everything it missed when it comes back - which is what lets a mirror on
// an instance that was briefly unreachable converge without a resync.
//
// Typing, presence and call state are the exception (ephemeralPath): they describe the
// moment and are superseded within seconds, so they are sent once, from memory, and
// dropped if the peer cannot be reached right then.
//
// The API drains the outbox (startOutbox). The gateway writes entries too (it relays
// presence, which is ephemeral, but nothing assumes it stays that way) and wakes the API
// over Redis. With several API replicas, each peer's entries are drained by one of them at a
// time: its worker holds the peer's lease (internal/cluster) while it sends, and lets it go
// when the queue is empty, so the next wake-up may land anywhere.
//
// A lease alone does not keep the order through a stall. A worker that pauses (GC, a hung
// network, SIGSTOP) longer than the lease comes back to a peer another replica has served
// since, holding a batch it read before the takeover. So the worker acts only as a
// continuous owner (ownOutbox): before each send and before each delete it renews the lease
// with a check that fails if the lease lapsed even for a moment, and it gives each send a
// deadline that ends well before the lease could go to someone else. A worker that lost the
// lease drops its batch unsent and undeleted and starts over from the store, as whoever
// holds the lease does. What remains is a request already handed to the network when its
// sender stalled: it can still reach the peer after the new owner's sends (a duplicate, or an
// old relay late), no later than the peer's clock-skew window on signed requests. Receivers
// are idempotent for that reason.

const (
	outboxTTL         = 7 * 24 * time.Hour // an entry nobody could deliver in this time is dropped
	outboxBatch       = 50
	outboxMinDelay    = time.Second
	outboxMaxDelay    = 30 * time.Second
	outboxPoll        = 2 * time.Minute // an idle worker looks anyway, for entries another process wrote
	outboxSendTimeout = 30 * time.Second
	outboxBehind      = 5 * time.Second // a relay waiting longer than this means the peer is not keeping up
	// outboxLeaseTTL outlasts one send (outboxSendTimeout) and one backoff (outboxMaxDelay),
	// the longest a worker goes between renewals; it is also how long a replica waits for a
	// holder that died to let go.
	outboxLeaseTTL = time.Minute
)

// outboxLease is the peer's cluster.Lease, an interface so tests can take it away.
type outboxLease interface {
	Acquire(ctx context.Context) (bool, error)
	Renew(ctx context.Context) (bool, error)
	HeldUntil() time.Time
	Release(ctx context.Context)
}

func (s *Service) leaseTTL() time.Duration {
	if s.outboxLeaseTTL > 0 {
		return s.outboxLeaseTTL
	}
	return outboxLeaseTTL
}

func (s *Service) newOutboxLease(domain string) outboxLease {
	if s.outboxLeaseFor != nil {
		return s.outboxLeaseFor(domain)
	}
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
	}
	return cluster.NewLease(s.redis, prefix, "federation:outbox:"+domain, s.leaseTTL())
}

// ephemeralPath reports whether a relay to this path is worth nothing once stale.
func ephemeralPath(path string) bool {
	return path == "/rooms/typing" || path == "/users/presence" || strings.HasPrefix(path, "/rooms/voice/")
}

type peerOutbox struct {
	wake chan struct{}
}

// send relays one request to a peer. Federation is fire-and-forget from the sender's
// point of view: the local write already succeeded, and a peer being slow or down must
// never fail or delay the user's own request.
func (s *Service) send(domain, method, path string, body any) {
	if ephemeralPath(path) {
		s.enqueue(domain, func() { s.deliverOnce(domain, method, path, body) })
		return
	}
	raw, err := json.Marshal(body)
	if err != nil {
		logger.Err("federation", err, map[string]any{"peer": domain, "path": path})
		return
	}
	if err := s.queueRelay(domain, method, path, raw); err != nil {
		// The store is the durable part; without it the relay is still worth one try.
		logger.Err("federation", err, map[string]any{"peer": domain, "path": path, "stage": "outbox"})
		s.enqueue(domain, func() { s.deliverOnce(domain, method, path, json.RawMessage(raw)) })
	}
}

// queueRelay writes a relay to the peer's outbox and wakes its worker. Once it returns nil
// the relay is durable.
func (s *Service) queueRelay(domain, method, path string, raw []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e := &OutboxEntry{Domain: domain, Seq: id.Next(), Method: method, Path: path, Body: string(raw), CreatedAt: time.Now().UTC()}
	if err := s.repo.PutOutbox(ctx, e, outboxTTL); err != nil {
		return err
	}
	s.wakeOutbox(domain)
	return nil
}

// peerBehind reports whether relays to a peer have been waiting long enough that it is down
// or catching up, not merely busy. A store that cannot say counts as not behind.
func (s *Service) peerBehind(ctx context.Context, domain string) bool {
	head, err := s.repo.ListOutbox(ctx, domain, 1)
	if err != nil {
		logger.Err("federation", err, map[string]any{"peer": domain, "stage": "outbox"})
		return false
	}
	return len(head) > 0 && time.Since(head[0].CreatedAt) > outboxBehind
}

// deliverWith is the one call that hands a relay to a peer: the signed client.
func (s *Service) deliverWith(ctx context.Context, domain, method, path string, body any) error {
	if path == "/announcements/deliver" {
		raw, ok := body.(json.RawMessage)
		if !ok {
			return errors.New("unexpected announcement outbox body")
		}
		filtered, err := s.pendingAnnouncement(ctx, domain, raw)
		if err != nil || filtered == nil {
			return err
		}
		body = filtered
	}
	_, err := s.client.Do(ctx, domain, method, path, body, nil)
	return err
}

// deliverOnce sends an ephemeral relay: one attempt, from memory.
func (s *Service) deliverOnce(domain, method, path string, body any) {
	ctx, cancel := context.WithTimeout(context.Background(), outboxSendTimeout)
	defer cancel()
	if err := s.deliver(ctx, domain, method, path, body); err != nil {
		logger.Err("federation", err, map[string]any{"peer": domain, "method": method, "path": path})
		return
	}
	s.touchPeer(ctx, domain)
}

func (s *Service) outboxChannel() string {
	return s.cfg.Database.Redis.CachePrefix + "federation:outbox"
}

// wakeOutbox tells the peer's worker there is something to send. Over Redis too, as the
// worker holding the peer's lease may be another replica's; a process that runs no workers
// (the gateway) only tells Redis.
func (s *Service) wakeOutbox(domain string) {
	s.outMu.Lock()
	on := s.outboxOn
	s.outMu.Unlock()
	if on {
		s.wakeLocal(domain)
	}
	s.notifyOutbox(domain)
}

// wakeLocal wakes this process's worker for the peer, starting it if this is the first relay
// to that peer since the process started.
func (s *Service) wakeLocal(domain string) {
	s.outMu.Lock()
	if !s.outboxOn {
		s.outMu.Unlock()
		return
	}
	if s.outboxes == nil {
		s.outboxes = map[string]*peerOutbox{}
	}
	ob, ok := s.outboxes[domain]
	if !ok {
		ob = &peerOutbox{wake: make(chan struct{}, 1)}
		s.outboxes[domain] = ob
		ctx := s.outboxCtx
		if ctx == nil {
			ctx = context.Background()
		}
		safego.Go("federation", func() { s.runOutbox(ctx, domain, ob) })
	}
	s.outMu.Unlock()
	select {
	case ob.wake <- struct{}{}:
	default:
	}
}

func (s *Service) notifyOutbox(domain string) {
	if s.redis == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.redis.Publish(ctx, s.outboxChannel(), domain).Err(); err != nil {
		logger.Err("federation", err, map[string]any{"peer": domain, "stage": "outbox wake"})
	}
}

// startOutbox (API only) resumes delivery to every peer with entries waiting and listens
// for wake-ups from other processes. Called before the API serves requests, so what was
// queued when the process last stopped goes out ahead of anything new.
func (s *Service) startOutbox(ctx context.Context) {
	s.outMu.Lock()
	s.outboxOn = true
	s.outboxCtx = ctx
	s.outMu.Unlock()
	domains, err := s.repo.ListOutboxDomains(ctx)
	if err != nil {
		logger.Err("federation", err, map[string]any{"stage": "outbox"})
	}
	for _, d := range domains {
		s.wakeLocal(d)
	}
	if len(domains) > 0 {
		logger.Info("federation", "resuming relays to %d peer(s)", len(domains))
	}
	if s.redis == nil {
		return
	}
	sub := s.redis.Subscribe(ctx, s.outboxChannel())
	safego.Go("federation", func() {
		defer sub.Close()
		ch := sub.Channel()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				s.wakeLocal(msg.Payload)
			}
		}
	})
}

// runOutbox is one peer's worker: send what is queued, oldest first; on a failure that
// may pass, wait (longer each time, up to outboxMaxDelay) and start from the head again,
// because the failed entry must still go before the ones after it.
//
// The worker sends only while it holds the peer's lease; another replica's worker holding it
// leaves this one waiting for a wake-up, or for the lease to run out.
func (s *Service) runOutbox(ctx context.Context, domain string, ob *peerOutbox) {
	delay := outboxMinDelay
	idle := time.NewTimer(outboxPoll)
	defer idle.Stop()
	lease := s.newOutboxLease(domain)
	defer lease.Release(context.Background())
	wait := func(d time.Duration) bool {
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(d)
		select {
		case <-ctx.Done():
			return false
		case <-ob.wake:
		case <-idle.C:
		}
		return true
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if !s.holdOutbox(ctx, lease, domain) {
			if !wait(s.leaseTTL()) {
				return
			}
			continue
		}
		entries, err := s.repo.ListOutbox(ctx, domain, outboxBatch)
		if err != nil {
			logger.Err("federation", err, map[string]any{"peer": domain, "stage": "outbox"})
			if !sleepCtx(ctx, jitter(delay)) {
				return
			}
			delay = nextDelay(delay)
			continue
		}
		if len(entries) == 0 {
			delay = outboxMinDelay
			// Nothing queued: the next wake-up may be any replica's to serve.
			lease.Release(ctx)
			if !wait(outboxPoll) {
				return
			}
			continue
		}
		lost := false
		for i := range entries {
			e := &entries[i]
			// The first entry too: the worker may have stalled while it listed them.
			end, ok := s.ownOutbox(ctx, lease, domain)
			if !ok {
				// The batch may be stale; whoever holds the peer starts from the head. A pause
				// first, so a lease that keeps lapsing cannot turn this into a busy loop.
				lost = true
				break
			}
			dctx, cancel := context.WithDeadline(ctx, end)
			err := s.deliver(dctx, domain, e.Method, e.Path, json.RawMessage(e.Body))
			cancel()
			if err == nil || permanentRelayError(err) {
				// The peer answered. Still the owner, so nobody else sent anything meanwhile
				// and the answer is in order; if not, leave the entry to the new owner, which
				// may send it again (a duplicate) but never after something newer.
				if _, ok := s.ownOutbox(ctx, lease, domain); !ok {
					lost = true
					break
				}
				if err == nil {
					delay = outboxMinDelay
				}
				s.finishEntry(ctx, domain, e, err)
				continue
			}
			s.peerFailing(ctx, domain, err)
			logger.Warn("federation", "relay %s %s to %s failed: %v - retrying in %s", e.Method, e.Path, domain, err, jitter(delay).Round(time.Second))
			if !sleepCtx(ctx, jitter(delay)) {
				return
			}
			delay = nextDelay(delay)
			break
		}
		if lost && !sleepCtx(ctx, jitter(outboxMinDelay)) {
			return
		}
	}
}

// holdOutbox takes or renews the peer's lease before the worker reads the queue. Without
// confirmed ownership the worker waits: a Redis that cannot answer stops delivery rather than
// risk two replicas sending to one peer, and the queue goes out once Redis is back.
func (s *Service) holdOutbox(ctx context.Context, lease outboxLease, domain string) bool {
	ok, err := lease.Acquire(ctx)
	if err != nil {
		logger.Warn("federation", "outbox lease for %s unavailable (%v); waiting", domain, err)
		return false
	}
	return ok
}

// ownOutbox confirms the worker has held the peer's lease without a break since it read its
// batch, and returns when a send must be over by: outboxSendTimeout from now, cut short so
// that it ends a margin (a sixth of the lease, for clocks that disagree on how long a second
// is) before Redis could hand the lease to another replica. A renewal that fails, errs, or
// leaves too little time means the worker must stop acting on what it read.
func (s *Service) ownOutbox(ctx context.Context, lease outboxLease, domain string) (time.Time, bool) {
	ok, err := lease.Renew(ctx)
	if err != nil {
		logger.Warn("federation", "outbox lease for %s unavailable (%v); waiting", domain, err)
	}
	if !ok {
		return time.Time{}, false
	}
	return sendDeadline(time.Now(), lease.HeldUntil(), s.leaseTTL())
}

// sendDeadline is when a send started now must be over: outboxSendTimeout from now, or a
// sixth of the lease before heldUntil if that comes first. ok is false when less than
// outboxMinDelay (or a sixth of a shorter lease) would be left, which only a renewal that
// itself stalled can cause.
func sendDeadline(now, heldUntil time.Time, ttl time.Duration) (time.Time, bool) {
	end := heldUntil.Add(-ttl / 6)
	if d := now.Add(outboxSendTimeout); d.Before(end) {
		end = d
	}
	return end, end.Sub(now) >= min(outboxMinDelay, ttl/6)
}

// finishEntry removes an entry the peer took, or one it refused for good (which still
// means the peer answered).
func (s *Service) finishEntry(ctx context.Context, domain string, e *OutboxEntry, refused error) {
	if refused != nil {
		logger.Warn("federation", "relay %s %s to %s dropped: %v", e.Method, e.Path, domain, refused)
	}
	s.peerRecovered(ctx, domain)
	if err := s.repo.DeleteOutbox(ctx, domain, e.Seq); err != nil {
		logger.Err("federation", err, map[string]any{"peer": domain, "seq": e.Seq, "stage": "outbox"})
	}
}

// permanentRelayError: the peer answered and will not take this request, so retrying
// would only repeat the refusal. Everything else - unreachable, timed out, a 5xx, a rate
// limit - may pass later.
func permanentRelayError(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
			return false
		}
		return se.Status >= 400 && se.Status < 500
	}
	return errors.Is(err, ErrPeerNotAllowed)
}

func nextDelay(d time.Duration) time.Duration {
	d *= 2
	if d > outboxMaxDelay {
		d = outboxMaxDelay
	}
	return d
}

// jitter spreads retries so peers that went down together do not all knock at once.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// peerFailing records the first failure of an outage on the peer row, where
// GET /federation/peers shows it.
func (s *Service) peerFailing(ctx context.Context, domain string, err error) {
	s.outMu.Lock()
	if s.failing == nil {
		s.failing = map[string]bool{}
	}
	already := s.failing[domain]
	s.failing[domain] = true
	s.outMu.Unlock()
	if already {
		return
	}
	if e := s.repo.MarkPeerFailure(ctx, domain, err.Error(), time.Now().UTC()); e != nil {
		logger.Err("federation", e, map[string]any{"peer": domain, "stage": "outbox"})
	}
}

// peerRecovered clears the failure mark after the peer answered again.
func (s *Service) peerRecovered(ctx context.Context, domain string) {
	s.outMu.Lock()
	was := s.failing[domain]
	delete(s.failing, domain)
	s.outMu.Unlock()
	if was {
		if e := s.repo.ClearPeerFailure(ctx, domain); e != nil {
			logger.Err("federation", e, map[string]any{"peer": domain, "stage": "outbox"})
		}
		logger.Info("federation", "peer %s is reachable again", domain)
	}
	s.touchPeer(ctx, domain)
}
