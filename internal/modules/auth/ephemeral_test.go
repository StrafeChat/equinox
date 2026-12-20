package auth

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

type memEphemeralEntry struct {
	val     []byte
	count   int64
	expires time.Time
}

type memEphemeralStore struct {
	mu sync.Mutex
	m  map[string]memEphemeralEntry
}

func newMemEphemeralStore() *memEphemeralStore {
	return &memEphemeralStore{m: make(map[string]memEphemeralEntry)}
}

func (m *memEphemeralStore) k(ns, key string) string { return ns + "\x00" + key }

func (m *memEphemeralStore) Put(_ context.Context, ns, key string, val []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[m.k(ns, key)] = memEphemeralEntry{val: bytes.Clone(val), expires: time.Now().Add(ttl)}
	return nil
}

func (m *memEphemeralStore) Get(_ context.Context, ns, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.m[m.k(ns, key)]
	if !ok || time.Now().After(e.expires) {
		delete(m.m, m.k(ns, key))
		return nil, false, nil
	}
	return bytes.Clone(e.val), true, nil
}

func (m *memEphemeralStore) Take(_ context.Context, ns, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.m[m.k(ns, key)]
	delete(m.m, m.k(ns, key))
	if !ok || time.Now().After(e.expires) {
		return nil, false, nil
	}
	return bytes.Clone(e.val), true, nil
}

func (m *memEphemeralStore) ClaimOnce(_ context.Context, ns, key string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.k(ns, key)
	if e, ok := m.m[k]; ok && time.Now().Before(e.expires) {
		return false, nil
	}
	m.m[k] = memEphemeralEntry{val: []byte{1}, count: 1, expires: time.Now().Add(ttl)}
	return true, nil
}

func (m *memEphemeralStore) Incr(_ context.Context, ns, key string, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.k(ns, key)
	e, ok := m.m[k]
	if !ok || time.Now().After(e.expires) {
		m.m[k] = memEphemeralEntry{count: 1, expires: time.Now().Add(ttl)}
		return 1, nil
	}
	e.count++
	m.m[k] = e
	return e.count, nil
}

func (m *memEphemeralStore) Del(_ context.Context, ns string, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		delete(m.m, m.k(ns, key))
	}
	return nil
}

func TestAuthEphemeralStore_MFAAndTOTPReplayWithoutRedis(t *testing.T) {
	ctx := context.Background()
	st := newMemEphemeralStore()
	// redis is intentionally nil: every path below must use authState exclusively.
	s := &service{authState: st}

	u := &User{ID: 101, TOTPEnabled: true}
	ch, err := s.beginPendingMFA(ctx, u, false)
	if err != nil {
		t.Fatalf("beginPendingMFA: %v", err)
	}
	uid, err := s.loadPendingMFA(ctx, ch.Token)
	if err != nil || uid != 101 {
		t.Fatalf("loadPendingMFA: uid=%d err=%v", uid, err)
	}

	// Attempt budget burns token after mfaMaxAttempts.
	for i := 0; i < mfaMaxAttempts; i++ {
		if err := s.checkAndIncrementAttempts(ctx, ch.Token); err != nil {
			t.Fatalf("attempt %d unexpectedly failed: %v", i+1, err)
		}
	}
	if err := s.checkAndIncrementAttempts(ctx, ch.Token); !errors.Is(err, ErrMFATooManyAttempts) {
		t.Fatalf("attempt %d: got %v, want ErrMFATooManyAttempts", mfaMaxAttempts+1, err)
	}
	if _, err := s.loadPendingMFA(ctx, ch.Token); !errors.Is(err, ErrMFATokenInvalid) {
		t.Fatalf("burnt token should be invalid, got %v", err)
	}

	// TOTP replay protection without Redis.
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "StrafeTest", AccountName: "alice"})
	if err != nil {
		t.Fatalf("totp.Generate: %v", err)
	}
	code, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		t.Fatalf("totp.GenerateCode: %v", err)
	}
	if err := s.verifyTOTPCode(ctx, 101, code, key.Secret()); err != nil {
		t.Fatalf("first verifyTOTPCode: %v", err)
	}
	if err := s.verifyTOTPCode(ctx, 101, code, key.Secret()); !errors.Is(err, ErrInvalidTOTPCode) {
		t.Fatalf("replayed verifyTOTPCode: got %v, want ErrInvalidTOTPCode", err)
	}
}

func TestAuthEphemeralStore_EmailCooldownAndTokensWithoutRedis(t *testing.T) {
	ctx := context.Background()
	st := newMemEphemeralStore()
	s := &service{authState: st}

	fresh, err := s.takeCooldown(ctx, "verify", "42")
	if err != nil || !fresh {
		t.Fatalf("first takeCooldown: fresh=%v err=%v", fresh, err)
	}
	fresh, err = s.takeCooldown(ctx, "verify", "42")
	if err != nil || fresh {
		t.Fatalf("second takeCooldown should be blocked: fresh=%v err=%v", fresh, err)
	}
	s.releaseCooldown(ctx, "verify", "42")
	fresh, err = s.takeCooldown(ctx, "verify", "42")
	if err != nil || !fresh {
		t.Fatalf("after release takeCooldown: fresh=%v err=%v", fresh, err)
	}

	u := &User{ID: 42, Email: "alice@example.test"}
	tok, err := s.storeEmailToken(ctx, authNSEmailReset, s.passwordResetKey, u, time.Hour)
	if err != nil {
		t.Fatalf("storeEmailToken: %v", err)
	}
	raw, ok, err := st.Take(ctx, authNSEmailReset, mfaTokenHash(tok))
	if err != nil || !ok || len(raw) == 0 {
		t.Fatalf("first Take reset token: ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.Take(ctx, authNSEmailReset, mfaTokenHash(tok)); err != nil || ok {
		t.Fatalf("replayed Take reset token: ok=%v err=%v", ok, err)
	}
}
