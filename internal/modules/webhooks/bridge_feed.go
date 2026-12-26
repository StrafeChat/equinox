package webhooks

import (
	"context"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// The Strafe -> platform direction: the messages module tells this one about every message
// event in a space text room (messages.BridgeFeed), and each bridge there gets the events its
// driver may copy, already filtered, as BRIDGE_* on the driver's feed. Filtered out:
//
//   - people whose consent says no (bridge_consent.go), and members of other instances (their
//     choice cannot be read here yet: D-8, fails closed);
//   - the bridge's own messages and its driver's (loops), other bridges' unless
//     relay_other_bridges, bots' and webhooks' unless relay_bots;
//   - system messages, threads (the bridge's room only), anything from before the bridge.
//
// A deletion goes out whenever this bridge mapped a copy of the message, whoever wrote it,
// so copies can be removed - and a moderator's deletion of a message the bridge posted.

// feedCache remembers, within one event, the users and consent already looked up.
type feedCache struct {
	users  map[int64]*auth.User
	copies map[int64]bool
}

func newFeedCache() *feedCache {
	return &feedCache{users: map[int64]*auth.User{}, copies: map[int64]bool{}}
}

func (s *Service) feedUser(ctx context.Context, c *feedCache, uid int64) *auth.User {
	if u, ok := c.users[uid]; ok {
		return u
	}
	var u *auth.User
	if s.users != nil {
		u, _ = s.users.GetByID(ctx, uid)
	}
	c.users[uid] = u
	return u
}

// personCopied: a local person whose consent lets bridges copy them in the space.
func (s *Service) personCopied(ctx context.Context, c *feedCache, spaceID, uid int64) bool {
	if ok, seen := c.copies[uid]; seen {
		return ok
	}
	ok := s.copied(ctx, spaceID, uid)
	c.copies[uid] = ok
	return ok
}

// feedable says whether a bridge's driver may be given a message.
func (s *Service) feedable(ctx context.Context, c *feedCache, b *Webhook, m *messages.Message) bool {
	if m == nil || m.SystemType != "" || m.ID <= b.ID || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return false
	}
	st := b.BridgeSettings()
	if m.WebhookID != nil {
		if *m.WebhookID == b.ID {
			return false
		}
		if m.IsBridgeMessage() {
			return st.RelayOtherBridges
		}
		if m.IsWebhookMessage() {
			return st.RelayBots
		}
	}
	if m.SenderID == 0 || m.SenderID == b.DriverID() {
		return false
	}
	u := s.feedUser(ctx, c, m.SenderID)
	switch {
	case u == nil || u.IsDeleted():
		return false
	case u.Bot:
		return st.RelayBots
	case u.IsRemote():
		return false
	}
	return s.personCopied(ctx, c, b.SpaceID, u.ID)
}

// feedRoom is the active bridges of a space text room, or nothing.
func (s *Service) feedRoom(ctx context.Context, room *rooms.Room, anyState bool) []Webhook {
	if s.store == nil || s.bmsgs == nil || room == nil || room.SpaceID == nil || room.Type != rooms.TypeSpaceText {
		return nil
	}
	list, err := s.roomBridges(ctx, room.ID)
	if err != nil {
		return nil
	}
	if anyState {
		return list
	}
	if messages.Encrypted(room) {
		return nil
	}
	out := list[:0:0]
	for _, b := range list {
		if b.State == StateActive && b.Driver == DriverBot {
			out = append(out, b)
		}
	}
	return out
}

// entriesFor keeps a message's map entries of one bridge.
func entriesFor(all []MapEntry, bridgeID int64) []MapEntry {
	var out []MapEntry
	for _, e := range all {
		if e.BridgeID == bridgeID {
			out = append(out, e)
		}
	}
	return out
}

// messagePayload is BRIDGE_MESSAGE_CREATE's (and the backlog's) payload: the message as a bot
// reads it, without the message it replies to when that one's author is not copied, and with
// the copy of that one this bridge made or posted (reply_external) when there is one.
func (s *Service) messagePayload(ctx context.Context, c *feedCache, b *Webhook, m *messages.Message, base map[string]interface{}) map[string]interface{} {
	msg := make(map[string]interface{}, len(base))
	for k, v := range base {
		msg[k] = v
	}
	out := map[string]interface{}{
		"bridge_id": id.Format(b.ID),
		"room_id":   id.Format(m.RoomID),
		"message":   msg,
	}
	if m.ReplyToID == nil {
		return out
	}
	parent, _ := s.bmsgs.GetRoomMessage(ctx, m.RoomID, *m.ReplyToID)
	own := parent != nil && parent.WebhookID != nil && *parent.WebhookID == b.ID
	if parent == nil || !(own || s.feedable(ctx, c, b, parent)) {
		delete(msg, "referenced_message")
	}
	if parent != nil {
		if all, err := s.store.LookupMessage(ctx, m.RoomID, parent.ID); err == nil {
			if mine := entriesFor(all, b.ID); len(mine) > 0 {
				out["reply_external"] = map[string]interface{}{"external_message_id": mine[0].ExternalMessageID, "part": mine[0].Part}
			}
		}
	}
	return out
}

// MessageCreated (messages.BridgeFeed): BRIDGE_MESSAGE_CREATE.
func (s *Service) MessageCreated(ctx context.Context, room *rooms.Room, m *messages.Message) {
	list := s.feedRoom(ctx, room, false)
	if len(list) == 0 {
		return
	}
	c := newFeedCache()
	var base map[string]interface{}
	for i := range list {
		b := &list[i]
		if !s.feedable(ctx, c, b, m) {
			continue
		}
		if base == nil {
			base = s.bmsgs.MessageJSON(ctx, m, nil)
		}
		s.publishDriver(ctx, b, "BRIDGE_MESSAGE_CREATE", s.messagePayload(ctx, c, b, m, base))
	}
}

// MessageUpdated (messages.BridgeFeed): BRIDGE_MESSAGE_UPDATE, with where the bridge copied it.
func (s *Service) MessageUpdated(ctx context.Context, room *rooms.Room, m *messages.Message) {
	list := s.feedRoom(ctx, room, false)
	if len(list) == 0 {
		return
	}
	c := newFeedCache()
	var base map[string]interface{}
	var all []MapEntry
	loaded := false
	for i := range list {
		b := &list[i]
		if !s.feedable(ctx, c, b, m) {
			continue
		}
		if base == nil {
			base = s.bmsgs.MessageJSON(ctx, m, nil)
		}
		if !loaded {
			all, _ = s.store.LookupMessage(ctx, m.RoomID, m.ID)
			loaded = true
		}
		out := s.messagePayload(ctx, c, b, m, base)
		out["external"] = externalList(entriesFor(all, b.ID), false)
		s.publishDriver(ctx, b, "BRIDGE_MESSAGE_UPDATE", out)
	}
}

// MessageDeleted (messages.BridgeFeed): BRIDGE_MESSAGE_DELETE to every bridge holding a copy
// (whatever the author's consent, so the copy can go), to one the message would have reached,
// and to the bridge that posted it when someone other than its driver deleted it.
func (s *Service) MessageDeleted(ctx context.Context, room *rooms.Room, m *messages.Message, actorID int64) {
	list := s.feedRoom(ctx, room, true)
	if len(list) == 0 || m == nil {
		return
	}
	c := newFeedCache()
	all, _ := s.store.LookupMessage(ctx, m.RoomID, m.ID)
	for i := range list {
		b := &list[i]
		mine := entriesFor(all, b.ID)
		own := m.WebhookID != nil && *m.WebhookID == b.ID
		var byModerator bool
		switch {
		case own:
			if actorID == b.DriverID() {
				continue // the driver deleted it itself
			}
			byModerator = true
		case len(mine) > 0 || (b.State == StateActive && s.feedable(ctx, c, b, m)):
			author := m.SenderID
			if m.IsWebhookMessage() {
				author = 0
			}
			byModerator = actorID != 0 && actorID != author
		default:
			continue
		}
		s.publishDriver(ctx, b, "BRIDGE_MESSAGE_DELETE", map[string]interface{}{
			"bridge_id":    id.Format(b.ID),
			"room_id":      id.Format(m.RoomID),
			"message_id":   id.Format(m.ID),
			"external":     externalList(mine, false),
			"by_moderator": byModerator,
		})
	}
}

// ReactionChanged (messages.BridgeFeed): BRIDGE_REACTION_ADD / _REMOVE, by people the bridge
// may copy, other bridges' puppets with relay_other_bridges, bots with relay_bots; never the
// bridge's own puppets.
func (s *Service) ReactionChanged(ctx context.Context, room *rooms.Room, msgID, userID int64, emoji string, puppet *messages.PuppetRef, added bool) {
	list := s.feedRoom(ctx, room, false)
	if len(list) == 0 {
		return
	}
	c := newFeedCache()
	all, _ := s.store.LookupMessage(ctx, room.ID, msgID)
	event := "BRIDGE_REACTION_ADD"
	if !added {
		event = "BRIDGE_REACTION_REMOVE"
	}
	for i := range list {
		b := &list[i]
		st := b.BridgeSettings()
		mine := entriesFor(all, b.ID)
		if msgID <= b.ID && len(mine) == 0 {
			continue // a message from before the bridge, never copied
		}
		var who map[string]interface{}
		if puppet != nil {
			if puppet.BridgeID == b.ID || !st.RelayOtherBridges {
				continue
			}
			who = map[string]interface{}{
				"id": id.Format(puppet.PuppetID), "username": puppet.Name, "display_name": puppet.Name,
				"avatar": nil, "bot": true,
				"puppet": messages.PuppetJSON(*puppet),
			}
		} else {
			if userID == b.DriverID() {
				continue
			}
			u := s.feedUser(ctx, c, userID)
			switch {
			case u == nil || u.IsDeleted() || u.IsRemote():
				continue
			case u.Bot:
				if !st.RelayBots {
					continue
				}
			case !s.personCopied(ctx, c, b.SpaceID, u.ID):
				continue
			}
			who = publicUser(u)
		}
		s.publishDriver(ctx, b, event, map[string]interface{}{
			"bridge_id":  id.Format(b.ID),
			"room_id":    id.Format(room.ID),
			"message_id": id.Format(msgID),
			"external":   externalList(mine, false),
			"user":       who,
			"emoji":      emoji,
		})
	}
}

// Puppets (messages.PuppetDirectory) names bridged people for reactor lists.
func (s *Service) Puppets(ctx context.Context, ids []int64) map[int64]messages.PuppetRef {
	if s.store == nil || len(ids) == 0 {
		return nil
	}
	out := map[int64]messages.PuppetRef{}
	bridges := map[int64]*Webhook{}
	for _, pid := range ids {
		p, err := s.store.GetPuppetByID(ctx, pid)
		if err != nil || p == nil {
			continue
		}
		b, seen := bridges[p.BridgeID]
		if !seen {
			b, _ = s.repo.Get(ctx, p.BridgeID)
			bridges[p.BridgeID] = b
		}
		ref := messages.PuppetRef{BridgeID: p.BridgeID, PuppetID: p.PuppetID, Name: p.Name, Avatar: p.Avatar}
		if b != nil {
			ref.Platform = b.Platform
			ref.PlatformName = b.PlatformName
		}
		out[pid] = ref
	}
	return out
}
