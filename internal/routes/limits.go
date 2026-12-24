package routes

import (
	"context"
	"math"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

var (
	limiterRedis  atomic.Pointer[redis.Client]
	limiterBucket atomic.Uint64
)

// initLimiterStorage wires Redis as the backing store for all route rate limiters so
// counters are shared across API replicas and bounded in memory by Redis TTLs. Passing nil
// (e.g. in unit tests) falls back to Fiber's in-process memory storage.
func initLimiterStorage(rdb *redis.Client) {
	limiterRedis.Store(rdb)
}

func nextLimiterStorage() fiber.Storage {
	rdb := limiterRedis.Load()
	if rdb == nil {
		return nil
	}
	id := limiterBucket.Add(1)
	return &redisLimiterStorage{
		rdb:    rdb,
		prefix: "equinox:rl:" + strconv.FormatUint(id, 10) + ":",
	}
}

type redisLimiterStorage struct {
	rdb    *redis.Client
	prefix string
}

func (s *redisLimiterStorage) Get(key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.GetWithContext(ctx, key)
}

func (s *redisLimiterStorage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	val, err := s.rdb.Get(ctx, s.prefix+key).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	return val, err
}

func (s *redisLimiterStorage) Set(key string, val []byte, exp time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.SetWithContext(ctx, key, val, exp)
}

func (s *redisLimiterStorage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	return s.rdb.Set(ctx, s.prefix+key, val, exp).Err()
}

func (s *redisLimiterStorage) Delete(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.DeleteWithContext(ctx, key)
}

func (s *redisLimiterStorage) DeleteWithContext(ctx context.Context, key string) error {
	return s.rdb.Del(ctx, s.prefix+key).Err()
}

func (s *redisLimiterStorage) Reset() error                           { return nil }
func (s *redisLimiterStorage) ResetWithContext(context.Context) error { return nil }
func (s *redisLimiterStorage) Close() error                           { return nil }

// securityLimiter enforces a globally consistent fixed-window rate limit on
// security-critical routes (auth, 2FA, SSO, OAuth token, invites, reports). When
// REGIONAL_SCYLLA_LIMITS=true, counts are enforced atomically across all regions via
// Scylla SERIAL CAS and fail closed (503) if Scylla is unavailable. Otherwise it falls
// back to the existing Fiber limiter storage.
func securityLimiter(bucket string, max int, per time.Duration, keyGen func(fiber.Ctx) string) fiber.Handler {
	if keyGen == nil {
		keyGen = clientKey
	}
	fallback := limiter.New(limiter.Config{
		KeyGenerator: keyGen,
		Max:          max,
		Expiration:   per,
		Storage:      nextLimiterStorage(),
		LimitReached: rateLimited,
	})
	return func(c fiber.Ctx) error {
		rl := cluster.ScyllaRateLimiterAuthority()
		if rl == nil {
			return fallback(c)
		}
		allowed, retryAfter, err := rl.Allow(c.Context(), bucket, keyGen(c), max, per)
		if err != nil {
			logger.Err("ratelimit", err, map[string]any{"bucket": bucket})
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
				"error": "service temporarily unavailable",
			})
		}
		if !allowed {
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			c.Set("Retry-After", strconv.Itoa(secs))
			return rateLimited(c)
		}
		return c.Next()
	}
}

// perUserLimiter rate-limits a route per signed-in account (falling back to the client
// address), so one account cannot flood an endpoint from many addresses and one NAT does not
// throttle everyone behind it. Mount it after RequireAuth.
func perUserLimiter(max int, per time.Duration) fiber.Handler {
	return limiter.New(limiter.Config{
		Max:          max,
		Expiration:   per,
		Storage:      nextLimiterStorage(),
		KeyGenerator: accountKey,
		LimitReached: rateLimited,
	})
}

// Keep separate budgets so starting a ceremony cannot exhaust its finish allowance.
func passkeyRegistrationLimiter(step string) fiber.Handler {
	return securityLimiter("passkey_register_"+step, 10, time.Minute, accountKey)
}

func accountKey(c fiber.Ctx) string {
	if u := auth.GetUser(c); u != nil {
		return "u:" + strconv.FormatInt(u.ID, 10)
	}
	return clientKey(c)
}

// clientKey is the limiter key for a client that has not signed in: its address, with an
// IPv6 address reduced to its /64. A residential connection has 2^64 of those, and a
// budget per address would be no budget at all; IPv4 stays per address.
func clientKey(c fiber.Ctx) string {
	ip := net.ParseIP(c.IP())
	if ip == nil {
		return "ip:" + c.IP()
	}
	if v4 := ip.To4(); v4 != nil {
		return "ip:" + v4.String()
	}
	return "ip6:" + ip.Mask(net.CIDRMask(64, 128)).String()
}

// perPeerLimiter throttles a signed server-to-server route by the instance calling it.
// Mounted after RequireInstance, which is what records the requester; before it the key
// would be an IP, and a peer's IP is not its identity.
func perPeerLimiter(max int, per time.Duration) fiber.Handler {
	return limiter.New(limiter.Config{
		Max:        max,
		Expiration: per,
		Storage:    nextLimiterStorage(),
		KeyGenerator: func(c fiber.Ctx) string {
			if d := federation.RequesterDomain(c); d != "" {
				return "peer:" + d
			}
			return clientKey(c)
		},
		LimitReached: rateLimited,
	})
}

// rateLimited is the shared 429 body: JSON with retry_after seconds, the same shape as a
// slowmode refusal, so the client shows "slow down" with a countdown instead of choking on
// Fiber's plain-text default. The limiter has already set Retry-After when it calls this.
func rateLimited(c fiber.Ctx) error {
	retry := 0
	if v := c.Response().Header.Peek("Retry-After"); len(v) > 0 {
		if n, err := strconv.Atoi(string(v)); err == nil {
			retry = n
		}
	}
	return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
		"error":       "you're doing that too fast - slow down a moment",
		"retry_after": retry,
	})
}
