package spaces

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/safego"
)

// birthdayMarkerTTL keeps the once-a-day and per-member dedup keys around well past the day
// they guard, so a late or restarted run never double-posts.
const birthdayMarkerTTL = 48 * time.Hour

func (s *Service) redisKeyPrefix() string {
	if s.cfg == nil {
		return ""
	}
	p := s.cfg.Database.Redis.CachePrefix
	if p != "" && !strings.HasSuffix(p, ":") {
		p += ":"
	}
	return p
}

// StartBirthdayWorker runs a daily pass that wishes opted-in members a happy birthday in the
// birthday room of each space that configured one. A failed read retries on the next hourly tick,
// guarded by a Redis key so neither a restart nor a second API replica double-announces. It
// needs Redis (for the guard) and a system messenger (to post); without either it is a no-op.
func (s *Service) StartBirthdayWorker(ctx context.Context) {
	if s.redis == nil || s.systemMessenger == nil {
		return
	}
	safego.Go("spaces", func() {
		// A short initial delay lets the process finish starting before the first pass.
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				s.runBirthdays(ctx, time.Now().UTC())
			case <-ticker.C:
				s.runBirthdays(ctx, time.Now().UTC())
			}
		}
	})
}

func (s *Service) runBirthdays(ctx context.Context, now time.Time) {
	dateKey := now.Format("2006-01-02")
	// One winner per UTC day does the work.
	runKey := s.redisKeyPrefix() + "birthday:run:" + dateKey
	ok, err := s.redis.SetNX(ctx, runKey, "1", birthdayMarkerTTL).Result()
	if err != nil || !ok {
		return
	}
	month, day := int(now.Month()), now.Day()
	retry := s.greetBirthdaysOn(ctx, month, day, dateKey)
	if auth.CelebrateLeapBirthdays(now) {
		retry = s.greetBirthdaysOn(ctx, 2, 29, dateKey) || retry
	}
	if retry {
		// Keep successful per-space greetings claimed. Only the daily scan retries.
		if err := s.redis.Del(context.WithoutCancel(ctx), runKey).Err(); err != nil {
			logger.Err("spaces", err, map[string]any{"step": "release birthday scan"})
		}
	}
}

// greetBirthdaysOn reports whether a read failed before a greeting could be sent.
func (s *Service) greetBirthdaysOn(ctx context.Context, month, day int, dateKey string) (retry bool) {
	userIDs, err := s.userRepo.ListBirthdaysOn(ctx, month, day)
	if err != nil {
		logger.Err("spaces", err, map[string]any{"birthday_month": month, "birthday_day": day})
		return true
	}
	for _, uid := range userIDs {
		u, err := s.userRepo.GetByID(ctx, uid)
		if err != nil {
			retry = true
			continue
		}
		if u == nil || !u.BirthdayOptIn || u.DateOfBirth.IsZero() {
			continue
		}
		// Trust but verify the index: skip anyone whose stored date doesn't actually match.
		if int(u.DateOfBirth.Month()) != month || u.DateOfBirth.Day() != day {
			continue
		}
		for _, spaceID := range u.Spaces {
			if err := s.announceBirthday(ctx, spaceID, u, dateKey); err != nil {
				retry = true
			}
		}
	}
	return retry
}

func (s *Service) announceBirthday(ctx context.Context, spaceID int64, u *auth.User, dateKey string) error {
	sp, err := s.repo.GetByID(ctx, spaceID)
	if err != nil || sp == nil || sp.BirthdayChannelID == nil {
		return err
	}
	room, err := s.roomRepo.GetByID(ctx, *sp.BirthdayChannelID)
	if err != nil || room == nil || room.SpaceID == nil || *room.SpaceID != spaceID || room.Type != rooms.TypeSpaceText {
		return err
	}
	// One greeting per member per space per day, even across replicas and restarts.
	dedup := s.redisKeyPrefix() + "birthday:done:" + id.Format(spaceID) + ":" + id.Format(u.ID) + ":" + dateKey
	ok, err := s.redis.SetNX(ctx, dedup, "1", birthdayMarkerTTL).Result()
	if err != nil || !ok {
		return err
	}
	// The room of a mirrored space lives at the origin, which cannot see a date of birth
	// held here: a greeting written into the local copy would reach nobody else and be gone
	// from the next history page, so the origin is asked to post it instead.
	if origin := s.mirrorOrigin(ctx, spaceID); origin != "" {
		if s.fed != nil {
			if err := s.fed.RemoteBirthdayGreeting(ctx, origin, spaceID, u); err != nil {
				logger.Err("spaces", err, map[string]any{"space_id": spaceID, "user_id": u.ID, "system_type": SystemBirthday})
			}
		}
		return nil
	}
	memberIDs, err := s.ListSpaceMemberUserIDs(ctx, spaceID)
	if err != nil {
		// We have not tried sending yet. A failed send, in contrast, may
		// already have posted the greeting and must keep its marker.
		s.redis.Del(context.WithoutCancel(ctx), dedup)
		return err
	}
	payload, err := json.Marshal(map[string]interface{}{
		"user_id": id.Format(u.ID),
		"message": sp.BirthdayMessage,
	})
	if err != nil {
		return err
	}
	if _, err := s.systemMessenger(ctx, room.ID, memberIDs, SystemBirthday, string(payload)); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "user_id": u.ID, "system_type": SystemBirthday})
	}
	return nil
}

// GreetBirthday posts the greeting for a member whose home instance reports today is their
// birthday. That instance holds the date and the opt-in and made the decision; all this adds
// is the same limit a local member has, one greeting a day per space.
func (s *Service) GreetBirthday(ctx context.Context, spaceID, userID int64) error {
	ok, err := s.repo.IsMember(ctx, spaceID, userID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	u, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if u == nil {
		return ErrNotMember
	}
	if s.redis != nil && s.systemMessenger != nil {
		return s.announceBirthday(ctx, spaceID, u, time.Now().UTC().Format("2006-01-02"))
	}
	return nil
}
