package connections

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/safego"
)

// The weekly re-check of public proofs (domain, fediverse): each day, the bucket of that weekday.
// A proof missing on MissesToUnverify checks in a row makes the connection unverified (kept,
// shown without the mark; its owner is told). OAuth connections are not re-checked: no token is
// kept to check with (spec D-3).

// StartRecheckWorker runs the re-check until ctx ends. Several API replicas may run it; a
// Redis claim per day makes one of them do the day's work.
func (s *Service) StartRecheckWorker(ctx context.Context) {
	safego.Go("connections-recheck", func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			s.recheckToday(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

func (s *Service) recheckToday(ctx context.Context) {
	now := s.now()
	if s.redis != nil {
		key := s.cfg.RedisPrefix + "conn:recheck:" + now.Format("2006-01-02")
		ok, err := s.redis.SetNX(ctx, key, "1", 26*time.Hour).Result()
		if err != nil || !ok {
			return
		}
	}
	s.RecheckBucket(ctx, int(now.Weekday()))
}

// RecheckBucket re-checks one bucket now.
func (s *Service) RecheckBucket(ctx context.Context, bucket int) {
	refs, err := s.repo.RecheckBucket(ctx, bucket)
	if err != nil {
		logger.Err("connections", err, map[string]any{"bucket": bucket, "step": "recheck list"})
		return
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		s.recheckOne(ctx, bucket, ref)
	}
}

func (s *Service) recheckOne(ctx context.Context, bucket int, ref RecheckRef) {
	conn, err := s.repo.Get(ctx, ref.UserID, ref.Provider, ref.ExternalID)
	if err != nil {
		return
	}
	owner, _ := s.users.GetByID(ctx, ref.UserID)
	if conn == nil || owner == nil {
		_ = s.repo.RemoveRecheck(ctx, bucket, ref)
		return
	}
	p, ok := s.providers[ref.Provider].(ProofProvider)
	if !ok || !p.Enabled() {
		return
	}
	found, err := p.Recheck(ctx, conn, owner)
	if err != nil {
		// Couldn't tell (the host was down): neither a hit nor a miss.
		return
	}
	now := s.now()
	conn.CheckedAt = now
	was := conn.Status
	if found {
		conn.Status, conn.Misses, conn.VerifiedAt = StatusVerified, 0, now
	} else {
		conn.Misses++
		if conn.Misses >= MissesToUnverify {
			conn.Status = StatusUnverified
		}
	}
	if err := s.repo.Put(ctx, conn); err != nil {
		logger.Err("connections", err, map[string]any{"user_id": ref.UserID, "step": "recheck save"})
		return
	}
	if conn.Status != was {
		s.changed(ctx, ref.UserID)
	}
}
