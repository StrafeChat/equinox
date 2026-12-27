package messages

import (
	"context"
	"slices"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
)

// withoutIgnorers drops from a new message's notify set everyone who ignores its sender: their
// mention badge does not move. Who was left out is remembered for the message's delete, which
// may only take back the mentions that were counted and cannot tell from the ignore as it
// stands by then. A failed lookup leaves the set whole - a badge too many, never one lost.
func (s *Service) withoutIgnorers(ctx context.Context, senderID, msgID int64, notify []int64) []int64 {
	if len(notify) == 0 || s.userRepo == nil {
		return notify
	}
	users, err := s.userRepo.GetByIDs(ctx, notify)
	if err != nil {
		logger.Err("messages", err, map[string]any{"step": "mention ignores"})
		return notify
	}
	var ignorers []int64
	for _, u := range users {
		if u.IgnoresUser(senderID) {
			ignorers = append(ignorers, u.ID)
		}
	}
	if len(ignorers) == 0 {
		return notify
	}
	s.rememberUncounted(ctx, msgID, ignorers)
	return slices.DeleteFunc(slices.Clone(notify), func(uid int64) bool { return slices.Contains(ignorers, uid) })
}

// withoutUncounted drops from a deleted message's notify set whoever withoutIgnorers and
// withoutOffline left out when it was sent.
func (s *Service) withoutUncounted(ctx context.Context, msgID int64, notify []int64) []int64 {
	if len(notify) == 0 || s.redis == nil {
		return notify
	}
	skipped, err := s.redis.SMembers(ctx, s.mentionsUncountedKey(msgID)).Result()
	if err != nil || len(skipped) == 0 {
		return notify
	}
	skip := make(map[string]struct{}, len(skipped))
	for _, uid := range skipped {
		skip[uid] = struct{}{}
	}
	return slices.DeleteFunc(slices.Clone(notify), func(uid int64) bool { _, ok := skip[id.Format(uid)]; return ok })
}

func (s *Service) mentionsUncountedKey(msgID int64) string {
	prefix := ""
	if s.cfg != nil {
		prefix = s.cfg.Database.Redis.CachePrefix
	}
	return prefix + "msg:mentions_uncounted:" + id.Format(msgID)
}
