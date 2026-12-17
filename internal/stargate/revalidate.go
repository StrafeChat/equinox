package stargate

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
)

// Re-read authoritative credentials even when a publisher died after persisting a
// revoke but before notification, or a stale Redis cache/index survived a failover.
// Optional room checks reconcile held access too; neither path replays events.
func (s *Server) revalidateConnection(ctx context.Context, c *Client, scheme, tokenHash string) {
	// Also fail closed if a dependency panics and safego recovers the worker.
	defer func() { _ = c.conn.Close() }()
	// Spread a reconnect burst over the first interval rather than read every session
	// at once. The next check is never scheduled later than the full interval.
	delay := s.recheckInterval/2 + time.Duration(rand.Int64N(max(int64(s.recheckInterval/2), 1)))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			checkCtx, cancel := context.WithTimeout(ctx, s.recheckTimeout)
			valid, err := s.connectionIdentityValid(checkCtx, c, scheme, tokenHash)
			if valid && err == nil && s.recheckRooms {
				valid, err = s.hub.connectionChannelsValid(checkCtx, c)
			}
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil || !valid {
				// Do not log the token or hash; an unavailable authority fails closed too.
				logger.Warn("stargate", "access revalidation refused connection for user_id=%d (read_failed=%t)", c.userID, err != nil)
				return
			}
			timer.Reset(s.recheckInterval)
		}
	}
}

func (s *Server) connectionIdentityValid(ctx context.Context, c *Client, scheme, tokenHash string) (bool, error) {
	if scheme == "Bot" {
		resolver, ok := s.resolve.(BotResolver)
		if !ok {
			return false, nil
		}
		user, err := resolver.ResolveBot(ctx, tokenHash)
		return err == nil && user != nil && user.Bot && user.ID == c.userID, err
	}
	user, session, err := s.resolve.Resolve(ctx, tokenHash)
	return err == nil && user != nil && user.ID == c.userID && session != nil && session.UserID == c.userID && session.SessionID == c.sessionID && session.RevokedAt.IsZero() && time.Now().UTC().Before(session.ExpiresAt), err
}
