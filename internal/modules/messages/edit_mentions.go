package messages

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// An edit changes who a message mentions. The message's lists follow its text, so highlights
// and searches agree with what it says, and so do the badges of those who have not read it yet:
// a mention badge is the number of unread messages that mention you. Nobody is sent a
// notification for an edit.

// errEditRaced: the message was edited again between reading it and writing this edit.
var errEditRaced = errors.New("the message was edited at the same time")

// editAttempts is how often an edit that lost to another one is worked out again.
const editAttempts = 5

// Mentioned is who a message mentions, as it is stored.
type Mentioned struct {
	Users    []int64
	Roles    []int64
	Everyone bool
	// Here narrows Everyone to those online (@here).
	Here bool
}

// MentionWrite is an edit's new mentions, worked out from the message as it was read: the
// write is refused (errEditRaced) once the message is no longer From.
type MentionWrite struct {
	From *Message
	To   Mentioned
}

func (m *Message) mentioned() Mentioned {
	return Mentioned{Users: m.Mentions, Roles: m.MentionRoles, Everyone: m.MentionEveryone, Here: m.MentionsHere()}
}

func (m *Message) setMentioned(to Mentioned) {
	m.Mentions, m.MentionRoles, m.MentionEveryone = to.Users, to.Roles, to.Everyone
	m.setMentionsHere(to.Here)
}

// names is how many people and roles the message names, as automod's limit counts them.
func (q Mentioned) names() int { return distinctCount(q.Users) + distinctCount(q.Roles) }

func (q Mentioned) same(o Mentioned) bool {
	return q.Everyone == o.Everyone && q.Here == o.Here && sameIDs(q.Users, o.Users) && sameIDs(q.Roles, o.Roles)
}

func sameIDs(a, b []int64) bool {
	x, y := idSet(a), idSet(b)
	if len(x) != len(y) {
		return false
	}
	for v := range x {
		if _, ok := y[v]; !ok {
			return false
		}
	}
	return true
}

// DeclaredMentions is who the edit of an end-to-end encrypted message says it mentions; nil
// from a client that says nothing about it, which leaves the message's mentions alone.
func (in *EditMessageInput) DeclaredMentions() *Mentioned {
	if in.Mentions == nil {
		return nil
	}
	return &Mentioned{
		Users: parseIDStrings(*in.Mentions), Roles: parseIDStrings(in.MentionRoles),
		Everyone: in.MentionEveryone || in.MentionHere, Here: in.MentionHere,
	}
}

// editedMentions is who a message mentions once its text is plaintext, before the rules on who
// may (allowedMentions). Someone a reply pinged without being written in it stays mentioned.
func (s *Service) editedMentions(ctx context.Context, m *Message, plaintext string) Mentioned {
	users, roles, everyone := parseMentions(plaintext)
	if m.ReplyToID != nil && len(m.Mentions) > 0 {
		was, _, _ := parseMentions(m.Plaintext)
		target := s.replyPingTarget(ctx, m.RoomID, m.ReplyToID)
		if target != 0 && slices.Contains(m.Mentions, target) && !slices.Contains(was, target) && !slices.Contains(users, target) {
			users = append(users, target)
		}
	}
	return Mentioned{Users: users, Roles: roles, Everyone: everyone, Here: everyone && onlyHere(plaintext)}
}

// allowedMentions holds an edit's mentions to what the message's sender may mention now, as a
// send's are. What the message already mentioned was allowed then and stays: fixing a typo
// does not take back an @everyone because the sender has lost the permission since.
func (s *Service) allowedMentions(ctx context.Context, room *rooms.Room, m *Message, to Mentioned) Mentioned {
	if room.SpaceID == nil || s.spaceAuth == nil || (!to.Everyone && len(to.Roles) == 0) {
		if room.SpaceID == nil {
			to.Roles = nil
		}
		return to
	}
	wide := s.mentionsWidely(ctx, room, m)
	if to.Everyone && !wide {
		to.Everyone = m.MentionEveryone
		to.Here = to.Everyone && (to.Here || m.MentionsHere())
	}
	if len(to.Roles) > 0 {
		pingable, err := s.spaceAuth.PingableRoles(ctx, *room.SpaceID, to.Roles, wide)
		if err != nil {
			pingable = nil
		}
		to.Roles = slices.DeleteFunc(slices.Clone(to.Roles), func(rid int64) bool {
			return !slices.Contains(pingable, rid) && !slices.Contains(m.MentionRoles, rid)
		})
	}
	return to
}

// enforceAutomodEditedMentions is automod's limit on mentions for an edit: one that names more
// people than before may not go past it. As for a send, the ping of a reply is not counted.
func (s *Service) enforceAutomodEditedMentions(ctx context.Context, p *spaces.SendPolicy, m *Message, to Mentioned) error {
	if to.names() <= m.mentioned().names() {
		return nil
	}
	err := enforceMentionLimit(p, to.Users, to.Roles)
	if err != nil && m.ReplyToID != nil {
		if target := s.replyPingTarget(ctx, m.RoomID, m.ReplyToID); slices.Contains(m.Mentions, target) {
			return enforceMentionLimit(p, without(to.Users, []int64{target}), to.Roles)
		}
	}
	return err
}

// messageUpdatePayload is the message object of MESSAGE_UPDATE. A client lays it over the copy
// it has, so what the message no longer mentions is said, not left out.
func (s *Service) messageUpdatePayload(ctx context.Context, m *Message) map[string]interface{} {
	out := s.messageEventPayloadEnriched(ctx, m)
	for key, none := range map[string]interface{}{
		"mentions": []string{}, "mention_roles": []string{}, "mention_users": []map[string]interface{}{},
		"mention_everyone": false, "mention_here": false,
	} {
		if _, ok := out[key]; !ok {
			out[key] = none
		}
	}
	return out
}

// reconcileMentions moves the mention badges an edit changed: up for whoever the message
// mentions now, down for whoever it no longer does, and only for those who have not read it.
// was is the message before the edit, m after it. relayed: this is a copy of a message from
// another instance, whose mentions may never have been counted here.
func (s *Service) reconcileMentions(ctx context.Context, room *rooms.Room, participants []int64, was, m *Message, relayed bool) {
	if room == nil || m.Silent() || was.mentioned().same(m.mentioned()) {
		return
	}
	if room.Type == rooms.TypeThread && s.threads != nil && !relayed {
		// Naming someone in a thread brings them into it, by an edit as by a message.
		s.threads.OnThreadMentions(ctx, room, senderUserID(m), without(m.Mentions, was.Mentions))
	}
	participants = s.spaceParticipants(ctx, room, participants)
	before, now := *was, *m
	s.badgeWork(ctx, m.ID, len(participants), func(ctx context.Context) {
		s.reconcileMentionsSync(ctx, room, participants, &before, &now, relayed)
	})
}

func (s *Service) reconcileMentionsSync(ctx context.Context, room *rooms.Room, participants []int64, was, m *Message, relayed bool) {
	named := func(m *Message) []int64 {
		return append(slices.Clone(m.Mentions), s.roleMentionHolders(ctx, room, m)...)
	}
	// Whose badge the message had moved: what its delete would take back.
	hereKnown := was.MentionsHere() && s.hereRemembered(ctx, was.ID)
	before := resolveMentionNotifySet(was.SenderID, participants, named(was), was.MentionEveryone && (!was.MentionsHere() || hereKnown))
	var untold []int64
	if relayed && len(before) > 0 && !s.mentionsCounted(ctx, m.ID) {
		// A copy that was only read, never counted: its old mentions stay uncounted, and being
		// mentioned all along is no news now.
		s.rememberUncounted(ctx, m.ID, before)
		untold, before = before, nil
	}
	before = s.withoutUncounted(ctx, m.ID, before)

	var want []int64
	switch now := named(m); {
	case m.MentionsHere() && was.MentionsHere():
		// The same @here: it reached those online when the message was sent, not those online now.
		want = resolveMentionNotifySet(m.SenderID, nil, append(now, before...), false)
	case m.MentionsHere():
		want = s.withoutOffline(ctx, m.ID, resolveMentionNotifySet(m.SenderID, participants, now, true), now)
	default:
		want = resolveMentionNotifySet(m.SenderID, participants, now, m.MentionEveryone)
	}
	want = s.withoutIgnorers(ctx, m.SenderID, m.ID, want)
	want = without(want, untold)

	s.takeBackMentions(ctx, room, m.ID, without(before, want))
	if added := without(want, before); len(added) > 0 {
		s.forgetUncounted(ctx, m.ID, added)
		if s.addMentions(ctx, room, m.ID, added) && relayed {
			s.markMentionsCounted(ctx, m.ID)
		}
	}
}

// without is a minus b, in a's order.
func without(a, b []int64) []int64 {
	skip := idSet(b)
	return slices.DeleteFunc(slices.Clone(a), func(uid int64) bool { _, ok := skip[uid]; return ok })
}

// addMentions raises the badge of everyone in userIDs who has not read msgID yet, and tells
// them. It reports whether there was anybody.
func (s *Service) addMentions(ctx context.Context, room *rooms.Room, msgID int64, userIDs []int64) bool {
	var unread []int64
	for _, uid := range userIDs {
		row, err := s.rooms.GetRoomRow(ctx, uid, room.ID)
		if err != nil || (row != nil && row.LastReadMessageID != nil && msgID <= *row.LastReadMessageID) {
			continue
		}
		unread = append(unread, uid)
	}
	if len(unread) == 0 {
		return false
	}
	if err := s.rooms.IncrementMentionCounts(ctx, room.ID, unread); err != nil {
		logger.Err("messages", err, map[string]any{"step": "count an edit's mentions"})
		return false
	}
	if s.redis == nil || s.cfg == nil {
		return true
	}
	sc := s.roomScope(ctx, room, room.ID)
	for _, uid := range unread {
		// The event names the room, and a private one is not for everybody to learn of.
		if room.SpaceID != nil && s.spaceAuth != nil {
			if perms, err := s.spaceAuth.EffectiveChannelPermissions(ctx, uid, *room.SpaceID, room.ID); err != nil || !permissions.Has(perms, permissions.PermViewRoom) {
				continue
			}
		}
		total, err := s.rooms.GetMentionCount(ctx, uid, room.ID)
		if err != nil {
			continue
		}
		row, err := s.rooms.GetRoomRow(ctx, uid, room.ID)
		if err != nil {
			continue
		}
		stargate.PublishToUserIn(ctx, s.redis, uid, sc, "MESSAGE_MENTION_UPDATE", map[string]interface{}{
			"room_id":       id.Format(room.ID),
			"mention_count": int64(row.DisplayMentionCount(total)),
			"message_id":    id.Format(msgID),
		}, s.region())
	}
	return true
}

// mentionsCounted reports whether a relayed message's mentions went into the badges here, for
// those it could reach at all: it may have found everybody offline (@here) or ignoring its sender.
func (s *Service) mentionsCounted(ctx context.Context, msgID int64) bool {
	if s.redis == nil {
		return true
	}
	n, err := s.redis.Exists(ctx, s.mentionsCountedKey(msgID), s.mentionsUncountedKey(msgID)).Result()
	return err == nil && n > 0
}

// forgetUncounted undoes rememberUncounted for those whose badge the message moves after all.
func (s *Service) forgetUncounted(ctx context.Context, msgID int64, userIDs []int64) {
	if s.redis == nil {
		return
	}
	for chunk := range slices.Chunk(userIDs, 1000) {
		members := make([]interface{}, len(chunk))
		for i, uid := range chunk {
			members[i] = id.Format(uid)
		}
		if err := s.redis.SRem(ctx, s.mentionsUncountedKey(msgID), members...).Err(); err != nil {
			logger.Err("messages", err, map[string]any{"step": "forget uncounted mentions"})
		}
	}
}

// badgeWork runs what an edit or a delete does to people's mention badges: straight away in a
// small room, off the request in one with many people. What belongs to one message runs in
// order.
func (s *Service) badgeWork(ctx context.Context, msgID int64, people int, work func(context.Context)) {
	if people <= 20 {
		work(ctx)
		return
	}
	enqueueRollback(msgID, func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		work(bgCtx)
	})
}
