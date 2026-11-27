package webhooks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/config"
)

// Tokens are "swh_" + base64url(32 random bytes): the prefix makes a leaked one findable by
// secret scanners (and `./strafe push`'s credential guard). Only hex(sha256(token)) is
// stored; the token itself is in the answer to create and to reset, and nowhere else.

// NewToken mints a token and its hash.
func NewToken(prefix string) (token, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	token = prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return token, HashToken(token), nil
}

// HashToken is the stored form of a token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// TokenMatches compares a presented token with a stored hash in constant time.
func TokenMatches(token, storedHash string) bool {
	if token == "" || storedHash == "" {
		return false
	}
	got := HashToken(token)
	return subtle.ConstantTimeCompare([]byte(got), []byte(storedHash)) == 1
}

// limiter is a fixed-window counter in Redis: every API replica shares it, and the key is
// a webhook, a room or a client address rather than an account.
type limiter struct {
	rdb    *redis.Client
	prefix string
}

// hit counts one request against key under rate; ok false with the time left when the
// budget is spent. Without Redis (or on a Redis error) everything passes: the limit is a
// brake, not a security gate.
func (l limiter) hit(ctx context.Context, key string, rate config.Rate) (ok bool, remaining int, retry time.Duration) {
	if l.rdb == nil || rate.Max <= 0 {
		return true, rate.Max, 0
	}
	k := l.prefix + key
	n, err := l.rdb.Incr(ctx, k).Result()
	if err != nil {
		return true, rate.Max, 0
	}
	if n == 1 {
		_ = l.rdb.PExpire(ctx, k, rate.Per).Err()
	}
	if n > int64(rate.Max) {
		ttl, err := l.rdb.PTTL(ctx, k).Result()
		if err != nil || ttl <= 0 {
			// A key that lost its expiry would block forever: give it one.
			_ = l.rdb.PExpire(ctx, k, rate.Per).Err()
			ttl = rate.Per
		}
		return false, 0, ttl
	}
	return true, rate.Max - int(n), 0
}

// spent reports whether key's budget is already used up, without counting.
func (l limiter) spent(ctx context.Context, key string, rate config.Rate) (bool, time.Duration) {
	if l.rdb == nil {
		return false, 0
	}
	v, err := l.rdb.Get(ctx, l.prefix+key).Result()
	if err != nil {
		return false, 0
	}
	n, _ := strconv.Atoi(v)
	if n < rate.Max {
		return false, 0
	}
	ttl, _ := l.rdb.PTTL(ctx, l.prefix+key).Result()
	if ttl <= 0 {
		ttl = rate.Per
	}
	return true, ttl
}
