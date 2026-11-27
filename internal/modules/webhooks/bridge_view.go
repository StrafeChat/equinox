package webhooks

import (
	"context"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// How bridges are written out. The summary is public (everyone who can view the room: what
// it is bridged with, by what); the full object adds the settings and the creator, for the
// room's managers and the driver. Neither ever carries a token or an external user id.

func (s *Service) driverUser(ctx context.Context, b *Webhook) *auth.User {
	d := b.DriverID()
	if d == 0 || s.users == nil {
		return nil
	}
	u, _ := s.users.GetByID(ctx, d)
	if u == nil || u.IsDeleted() {
		return nil
	}
	return u
}

// BridgeSummary is the public summary of a bridge.
func (s *Service) BridgeSummary(ctx context.Context, b *Webhook) map[string]interface{} {
	out := map[string]interface{}{
		"id":             id.Format(b.ID),
		"type":           TypeBridge,
		"space_id":       id.Format(b.SpaceID),
		"room_id":        id.Format(b.RoomID),
		"name":           b.Name,
		"avatar":         nil,
		"platform":       b.Platform,
		"platform_name":  nil,
		"remote":         nil,
		"driver":         b.Driver,
		"driver_id":      nil,
		"application_id": nil,
		"driver_name":    nil,
		"state":          b.State,
		"state_reason":   nil,
		"created_at":     b.CreatedAt,
	}
	if b.Avatar != "" {
		out["avatar"] = b.Avatar
	}
	if b.PlatformName != "" {
		out["platform_name"] = b.PlatformName
	}
	if r := b.RemoteInfo(); r != nil {
		rm := map[string]interface{}{"name": r.Name, "url": nil}
		if r.URL != "" {
			rm["url"] = r.URL
		}
		out["remote"] = rm
	}
	if b.StateReason != "" {
		out["state_reason"] = b.StateReason
	}
	if b.ApplicationID != nil {
		out["application_id"] = id.Format(*b.ApplicationID)
	}
	if d := b.DriverID(); d != 0 {
		out["driver_id"] = id.Format(d)
		if u := s.driverUser(ctx, b); u != nil {
			out["driver_name"] = displayName(u)
		}
	}
	return out
}

// BridgeJSON is the full bridge.
func (s *Service) BridgeJSON(ctx context.Context, b *Webhook) map[string]interface{} {
	out := s.BridgeSummary(ctx, b)
	st := b.BridgeSettings()
	out["settings"] = map[string]interface{}{
		"relay_bots":          st.RelayBots,
		"relay_other_bridges": st.RelayOtherBridges,
		"reply_pings":         st.ReplyPings,
		"allow_colour":        st.AllowColour,
		"show_profile_links":  st.ShowProfileLinks,
	}
	out["updated_at"] = b.UpdatedAt
	out["last_used_at"] = b.LastUsedAt
	out["creator"] = nil
	if s.users != nil && b.CreatorID != 0 {
		if u, _ := s.users.GetByID(ctx, b.CreatorID); u != nil && !u.IsDeleted() {
			out["creator"] = publicUser(u)
		}
	}
	return out
}

// publicUser is the small user object bridge payloads embed.
func publicUser(u *auth.User) map[string]interface{} {
	return map[string]interface{}{
		"id":           id.Format(u.ID),
		"username":     u.Username,
		"display_name": u.DisplayName,
		"avatar":       u.Avatar,
		"bot":          u.Bot,
	}
}

// PuppetJSON is a bridged person as the driver sees them (with their external id: the
// driver knows it already). Readers never get this object.
func PuppetJSON(p *Puppet, blocked bool) map[string]interface{} {
	out := map[string]interface{}{
		"puppet_id":        id.Format(p.PuppetID),
		"bridge_id":        id.Format(p.BridgeID),
		"external_user_id": p.ExternalUserID,
		"name":             p.Name,
		"avatar":           nil,
		"bot":              p.Bot,
		"profile_url":      nil,
		"blocked":          blocked,
		"last_seen_at":     p.LastSeenAt,
		"lookalike":        nil,
	}
	if p.Avatar != "" {
		out["avatar"] = p.Avatar
	}
	if p.ProfileURL != "" {
		out["profile_url"] = p.ProfileURL
	}
	if p.LookalikeID != 0 {
		out["lookalike"] = map[string]interface{}{"id": id.Format(p.LookalikeID), "username": p.LookalikeName}
	}
	return out
}

// blockJSON is a moderator's block as the room's moderators see it: the puppet id, never the
// external user id.
func (s *Service) blockJSON(ctx context.Context, bl *Block) map[string]interface{} {
	out := map[string]interface{}{
		"puppet_id":  id.Format(bl.PuppetID),
		"bridge_id":  id.Format(bl.BridgeID),
		"name":       bl.Name,
		"avatar":     nil,
		"reason":     nil,
		"blocked_at": bl.BlockedAt,
		"blocked_by": nil,
	}
	if bl.Reason != "" {
		out["reason"] = bl.Reason
	}
	if bl.BlockedBy != 0 {
		out["blocked_by"] = id.Format(bl.BlockedBy)
		if s.users != nil {
			if u, _ := s.users.GetByID(ctx, bl.BlockedBy); u != nil && !u.IsDeleted() {
				out["blocked_by"] = publicUser(u)
			}
		}
	}
	// avatar stays null: a puppet's avatar is another platform's URL, which readers only ever
	// load through the media proxy (the messages module signs those).
	return out
}
