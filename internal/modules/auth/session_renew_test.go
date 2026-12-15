package auth

import (
	"context"
	"sync"
	"testing"
	"time"
)

type renewingSessions struct {
	memSessions
	mu      sync.Mutex
	renewed []time.Time
	done    chan struct{}
}

func (r *renewingSessions) Renew(_ context.Context, _ *Session, expiresAt time.Time) error {
	r.mu.Lock()
	r.renewed = append(r.renewed, expiresAt)
	r.mu.Unlock()
	r.done <- struct{}{}
	return nil
}

func TestRenewIfStale(t *testing.T) {
	sessionLifetime.Store(int64(7 * 24 * time.Hour))
	repo := &renewingSessions{done: make(chan struct{}, 4)}
	now := time.Now().UTC()
	wait := func() bool {
		select {
		case <-repo.done:
			return true
		case <-time.After(200 * time.Millisecond):
			return false
		}
	}

	// Plenty of lifetime left: nothing to do.
	RenewIfStale(repo, &Session{TokenHash: "fresh", ExpiresAt: now.Add(6 * 24 * time.Hour)})
	if wait() {
		t.Fatal("a fresh session was renewed")
	}
	// Revoked or already expired: never renewed.
	RenewIfStale(repo, &Session{TokenHash: "revoked", ExpiresAt: now.Add(time.Hour), RevokedAt: now})
	RenewIfStale(repo, &Session{TokenHash: "expired", ExpiresAt: now.Add(-time.Minute)})
	if wait() {
		t.Fatal("a revoked or expired session was renewed")
	}
	// Under half its lifetime left: extended to a full lifetime from now, once.
	stale := &Session{TokenHash: "stale", ExpiresAt: now.Add(2 * 24 * time.Hour)}
	RenewIfStale(repo, stale)
	if !wait() {
		t.Fatal("a stale session was not renewed")
	}
	RenewIfStale(repo, stale)
	if wait() {
		t.Fatal("renewed twice within the retry window")
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if got := repo.renewed[0].Sub(now); got < 7*24*time.Hour-time.Minute || got > 7*24*time.Hour+time.Minute {
		t.Fatalf("renewed to %v from now, want 7 days", got)
	}
}
