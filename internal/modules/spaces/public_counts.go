package spaces

import (
	"context"
	"encoding/json"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type publicCounts struct {
	Members int
	Online  int
}

// Only approximate totals may be shared. Callers check the invite or widget
// and read its current settings on every request, including a cache hit.
func (s *Service) previewCounts(ctx context.Context, spaceID int64, presence bool) (publicCounts, error) {
	kind := "invite"
	if presence {
		kind = "widget"
	}
	key := s.redisKeyPrefix() + "space:public:" + kind + ":" + id.Format(spaceID)
	value, err, _ := s.previewReads.Do(key, func() (any, error) {
		cache := s.redis != nil && s.cfg != nil && s.cfg.Database.Redis.CacheEnabled
		if cache {
			var cached publicCounts
			if raw, err := s.redis.Get(ctx, key).Bytes(); err == nil && json.Unmarshal(raw, &cached) == nil {
				return cached, nil
			}
		}

		// Page through live members so a large space never puts the whole
		// roster or all of its user profiles in one request's working set.
		const pageSize = 100
		var totals publicCounts
		var after int64
		for {
			page, err := s.repo.ListMembersPage(ctx, spaceID, after, pageSize)
			if err != nil {
				return publicCounts{}, err
			}
			totals.Members += len(page)
			if presence && len(page) > 0 {
				ids := make([]int64, len(page))
				for i, m := range page {
					ids[i] = m.UserID
				}
				users, err := s.userRepo.GetByIDs(ctx, ids)
				if err != nil {
					// Preserve the member count, but never cache partial presence.
					cache = false
					presence = false
					totals.Online = 0
				} else {
					for _, u := range users {
						if u != nil && auth.ToPublicPresence(u.Presence, true).Status != "offline" {
							totals.Online++
						}
					}
				}
			}
			if len(page) < pageSize {
				break
			}
			after = page[len(page)-1].UserID
		}
		if cache {
			raw, _ := json.Marshal(totals)
			s.redis.Set(ctx, key, raw, 30*time.Second)
		}
		return totals, nil
	})
	if err != nil {
		return publicCounts{}, err
	}
	return value.(publicCounts), nil
}
