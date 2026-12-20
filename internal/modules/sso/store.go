package sso

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
)

// Store holds the short-lived records of a sign-in in progress: pending states (10 minutes),
// link and registration tickets (15), step-up tokens (5). Redis in production, so any API
// replica can finish what another started; memory in tests.
type Store interface {
	Put(ctx context.Context, key string, val []byte, ttl time.Duration) error
	// Get returns nil, nil for a missing key.
	Get(ctx context.Context, key string) ([]byte, error)
	// Take is Get and delete in one step: what makes a state single-use.
	Take(ctx context.Context, key string) ([]byte, error)
	Del(ctx context.Context, key string) error
}

type redisStore struct {
	rdb    *redis.Client
	prefix string
}

// NewRedisStore keeps the records under <prefix>sso:.
func NewRedisStore(rdb *redis.Client, prefix string) Store {
	return &redisStore{rdb: rdb, prefix: prefix + "sso:"}
}

func (r *redisStore) Put(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return r.rdb.Set(ctx, r.prefix+key, val, ttl).Err()
}

func (r *redisStore) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := r.rdb.Get(ctx, r.prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return b, err
}

func (r *redisStore) Take(ctx context.Context, key string) ([]byte, error) {
	b, err := r.rdb.GetDel(ctx, r.prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return b, err
}

func (r *redisStore) Del(ctx context.Context, key string) error {
	return r.rdb.Del(ctx, r.prefix+key).Err()
}

const ssoAuthStateNamespace = "sso"

type scyllaStore struct {
	store *cluster.ScyllaAuthState
}

// NewScyllaStore backs SSO single-use states, tickets and step-up tokens with
// durable Scylla SERIAL CAS (migration 072) so flows work across regions.
func NewScyllaStore(store *cluster.ScyllaAuthState) Store {
	return &scyllaStore{store: store}
}

func (s *scyllaStore) Put(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return s.store.Put(ctx, ssoAuthStateNamespace, key, val, ttl)
}

func (s *scyllaStore) Get(ctx context.Context, key string) ([]byte, error) {
	b, ok, err := s.store.Get(ctx, ssoAuthStateNamespace, key)
	if err != nil || !ok {
		return nil, err
	}
	return b, nil
}

func (s *scyllaStore) Take(ctx context.Context, key string) ([]byte, error) {
	b, ok, err := s.store.Take(ctx, ssoAuthStateNamespace, key)
	if err != nil || !ok {
		return nil, err
	}
	return b, nil
}

func (s *scyllaStore) Del(ctx context.Context, key string) error {
	return s.store.Del(ctx, ssoAuthStateNamespace, key)
}

type memEntry struct {
	val     []byte
	expires time.Time
}

// MemoryStore is a Store for tests and for a single process without Redis.
type MemoryStore struct {
	mu sync.Mutex
	m  map[string]memEntry
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{m: map[string]memEntry{}} }

func (m *MemoryStore) Put(_ context.Context, key string, val []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[key] = memEntry{val: append([]byte(nil), val...), expires: time.Now().Add(ttl)}
	return nil
}

func (m *MemoryStore) get(key string, del bool) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.m[key]
	if !ok {
		return nil
	}
	if del || time.Now().After(e.expires) {
		delete(m.m, key)
	}
	if time.Now().After(e.expires) {
		return nil
	}
	return e.val
}

func (m *MemoryStore) Get(_ context.Context, key string) ([]byte, error) {
	return m.get(key, false), nil
}

func (m *MemoryStore) Take(_ context.Context, key string) ([]byte, error) {
	return m.get(key, true), nil
}

func (m *MemoryStore) Del(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, key)
	return nil
}
