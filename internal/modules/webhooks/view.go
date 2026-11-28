package webhooks

import (
	"context"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// View is how a webhook is written out.
type View struct {
	// Creator embeds the public user who made it (never on token-authenticated reads,
	// Discord's rule).
	Creator bool
	// Token is shown with its URL only in the answers to create and to reset.
	Token string
}

// JSON is the webhook object (spec 3.2). disabled_reason is "encrypted" while its room is
// end-to-end encrypted: every execute is refused then.
func (s *Service) JSON(ctx context.Context, wh *Webhook, v View) map[string]interface{} {
	return s.json(ctx, wh, v, nil)
}

// JSONList writes a list, loading each room and creator once.
func (s *Service) JSONList(ctx context.Context, list []Webhook, v View) []map[string]interface{} {
	cache := &viewCache{rooms: map[int64]*rooms.Room{}, users: map[int64]*auth.User{}}
	out := make([]map[string]interface{}, 0, len(list))
	for i := range list {
		out = append(out, s.json(ctx, &list[i], v, cache))
	}
	return out
}

type viewCache struct {
	rooms map[int64]*rooms.Room
	users map[int64]*auth.User
}

func (s *Service) json(ctx context.Context, wh *Webhook, v View, cache *viewCache) map[string]interface{} {
	out := map[string]interface{}{
		"id":              id.Format(wh.ID),
		"type":            wh.Type,
		"space_id":        id.Format(wh.SpaceID),
		"room_id":         id.Format(wh.RoomID),
		"name":            wh.Name,
		"avatar":          nil,
		"application_id":  nil,
		"mass_mentions":   wh.MassMentions,
		"disabled_reason": nil,
		"created_at":      wh.CreatedAt,
		"last_used_at":    wh.LastUsedAt,
	}
	if wh.Avatar != "" {
		out["avatar"] = wh.Avatar
	}
	if wh.ApplicationID != nil {
		out["application_id"] = id.Format(*wh.ApplicationID)
	}
	if wh.IsFollower() {
		// What it follows (Discord's source_guild / source_channel): ids as the instance
		// hosting the announcement room names them, and the name it had when followed.
		src := map[string]interface{}{"label": wh.Remote}
		if wh.SourceSpaceID != nil {
			src["space_id"] = id.Format(*wh.SourceSpaceID)
		}
		if wh.SourceRoomID != nil {
			src["room_id"] = id.Format(*wh.SourceRoomID)
		}
		if wh.SourceDomain != "" {
			src["domain"] = wh.SourceDomain
		}
		out["source"] = src
	}
	var room *rooms.Room
	if cache != nil {
		room = cache.rooms[wh.RoomID]
	}
	if room == nil {
		room, _ = s.rooms.GetByID(ctx, wh.RoomID)
		if cache != nil && room != nil {
			cache.rooms[wh.RoomID] = room
		}
	}
	if room != nil && room.E2EEOn() {
		out["disabled_reason"] = "encrypted"
	}
	if v.Creator && s.users != nil && wh.CreatorID != 0 {
		var u *auth.User
		if cache != nil {
			u = cache.users[wh.CreatorID]
		}
		if u == nil {
			u, _ = s.users.GetByID(ctx, wh.CreatorID)
			if cache != nil && u != nil {
				cache.users[wh.CreatorID] = u
			}
		}
		if u != nil && !u.IsDeleted() {
			out["creator"] = map[string]interface{}{
				"id":           id.Format(u.ID),
				"username":     u.Username,
				"display_name": u.DisplayName,
				"avatar":       u.Avatar,
				"bot":          u.Bot,
			}
		}
	}
	if v.Token != "" {
		out["token"] = v.Token
		out["url"] = s.URL(wh.ID, v.Token)
	}
	return out
}

// URL is a webhook's execute URL: on this instance's public API address when it is
// configured (FEDERATION_PUBLIC_URL), else the path, which a client resolves against the API
// it is talking to.
func (s *Service) URL(webhookID int64, token string) string {
	return s.apiBase + "/webhooks/" + id.Format(webhookID) + "/" + token
}
