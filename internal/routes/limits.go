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

var limiterRedis atomic.Pointer[redis.Client]

func initLimiterStorage(rdb *redis.Client) {
	limiterRedis.Store(rdb)
}

// Increment and start the window in one Redis operation. A separate read and
// write loses hits across replicas, even if each replica holds its own lock.
var countRequest = redis.NewScript(`
local hits = redis.call('INCR', KEYS[1])
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then
    redis.call('PEXPIRE', KEYS[1], ARGV[1])
    ttl = tonumber(ARGV[1])
end
return {hits, ttl}
`)

// Named buckets share a budget even when replicas register routes in different
// orders. Only a setup without Redis (e.g. a unit test) uses local counters.
func sharedLimiter(bucket string, limit int, per time.Duration, keyGen func(fiber.Ctx) string) fiber.Handler {
	rdb := limiterRedis.Load()
	if rdb == nil {
		return limiter.New(limiter.Config{
			Max: limit, Expiration: per, KeyGenerator: keyGen, LimitReached: rateLimited,
		})
	}
	prefix := "equinox:rl:v2:" + bucket + ":"
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
		count, err := countRequest.Run(ctx, rdb, []string{prefix + keyGen(c)}, per.Milliseconds()).Int64Slice()
		cancel()
		if err != nil || len(count) != 2 {
			return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "service temporarily unavailable"})
		}
		reset := strconv.FormatInt(max(1, (count[1]+999)/1000), 10)
		remaining := int64(limit) - count[0]
		if remaining < 0 {
			c.Set(fiber.HeaderRetryAfter, reset)
			return rateLimited(c)
		}
		err = c.Next()
		c.Set("X-RateLimit-Limit", strconv.Itoa(limit))
		c.Set("X-RateLimit-Remaining", strconv.FormatInt(remaining, 10))
		c.Set("X-RateLimit-Reset", reset)
		return err
	}
}

// Use the registered pattern so changing an id does not create another bucket.
// Some routes apply both a short and a long window to the same account.
func routeLimiter(scope string, limit int, per time.Duration, keyGen func(fiber.Ctx) string) fiber.Handler {
	return sharedLimiter(scope+":"+per.String(), limit, per, func(c fiber.Ctx) string {
		r := c.Route()
		return r.Method + ":" + r.Path + ":" + keyGen(c)
	})
}

// securityLimiter enforces a globally consistent fixed-window rate limit on
// security-critical routes (auth, 2FA, SSO, OAuth token, invites, reports). When
// REGIONAL_SCYLLA_LIMITS=true, counts are enforced atomically across all regions via
// Scylla SERIAL CAS and fail closed (503) if Scylla is unavailable. Otherwise it falls
// back to the shared Redis counter.
func securityLimiter(bucket string, max int, per time.Duration, keyGen func(fiber.Ctx) string) fiber.Handler {
	if keyGen == nil {
		keyGen = clientKey
	}
	fallback := sharedLimiter("security:"+bucket, max, per, keyGen)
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

func ipLimiter(limit int, per time.Duration) fiber.Handler {
	return routeLimiter("address", limit, per, clientKey)
}

// perUserLimiter rate-limits a route per signed-in account (falling back to the client
// address), so one account cannot flood an endpoint from many addresses and one NAT does not
// throttle everyone behind it. Mount it after RequireAuth.
func perUserLimiter(max int, per time.Duration) fiber.Handler {
	return routeLimiter("account", max, per, accountKey)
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
	return routeLimiter("peer", max, per, func(c fiber.Ctx) string {
		if d := federation.RequesterDomain(c); d != "" {
			return "peer:" + d
		}
		return clientKey(c)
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
