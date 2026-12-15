package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/logger"
)

// Sessions are renewed while they are used: once less than half of a session's lifetime is
// left, a request or gateway connection made with it moves its expiry a full lifetime from
// now. A session therefore ends only after a whole lifetime of not being used (or when it is
// revoked) - not seven days after sign-in regardless. The hard expiry used to sign every
// desktop app out the first time it restarted (an update, say) after the seventh day, and a
// desktop sign-out forgets the account with its per-account settings (game sharing).

// SessionRenewer is a session store that can move a session's expiry. Optional: a store
// without it (the test fakes) simply never renews.
type SessionRenewer interface {
	Renew(ctx context.Context, s *Session, expiresAt time.Time) error
}

var sessionLifetime atomic.Int64

func init() { sessionLifetime.Store(int64(7 * 24 * time.Hour)) }

// ConfigureSessionLifetime sets the lifetime renewals extend to (SESSION_TTL_SECONDS, the
// lifetime a new session gets). Called once at start-up by the API and the gateway.
func ConfigureSessionLifetime(cfg *config.Config) {
	if cfg != nil && cfg.Session.TTLSeconds > 0 {
		sessionLifetime.Store(int64(time.Duration(cfg.Session.TTLSeconds) * time.Second))
	}
}

// renewAttempts keeps renewals of one session at most one per renewRetry, however many
// requests arrive in the meantime (token hash -> unix nanos of the last attempt).
var renewAttempts sync.Map

const renewRetry = 10 * time.Minute

// RenewIfStale extends a valid, unrevoked session that has used up half its lifetime. Never
// blocks the caller: the write happens in the background, and a failure only means the
// next request tries again.
func RenewIfStale(repo SessionRepository, s *Session) {
	if s == nil || !s.RevokedAt.IsZero() || s.TokenHash == "" {
		return
	}
	renewer, ok := repo.(SessionRenewer)
	if !ok {
		return
	}
	lifetime := time.Duration(sessionLifetime.Load())
	now := time.Now().UTC()
	if !now.Before(s.ExpiresAt) || s.ExpiresAt.Sub(now) > lifetime/2 {
		return
	}
	if last, seen := renewAttempts.Load(s.TokenHash); seen && now.Sub(time.Unix(0, last.(int64))) < renewRetry {
		return
	}
	renewAttempts.Store(s.TokenHash, now.UnixNano())
	sess := *s
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := renewer.Renew(ctx, &sess, now.Add(lifetime)); err != nil && !errors.Is(err, ErrSessionGone) {
			logger.Err("auth", err, map[string]any{"user_id": sess.UserID, "op": "session renew"})
		}
		// Old entries need not linger: the next renewal is half a lifetime away.
		time.AfterFunc(renewRetry, func() { renewAttempts.Delete(sess.TokenHash) })
	}()
}

// ErrSessionGone: the session was deleted before it could be renewed; nothing to do.
var ErrSessionGone = errors.New("session no longer exists")
