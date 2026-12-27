package messages

import (
	"context"
	"regexp"
	"slices"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// @here notifies the members who are online as the message is sent. It is an @everyone with a
// smaller audience: the message says mention_everyone, as it always has, with FlagMentionHere
// (mention_here to clients) beside it, so a client or an instance from before the difference
// goes on treating it as @everyone.
//
// Online is what others see: somebody invisible reads as offline and is left out, or a badge
// would tell them apart. Each instance judges its own people by its own record of who is there.

var mentionOnlyEveryoneRe = regexp.MustCompile(`(^|\W)@everyone(\W|$)`)

// MentionsHere: the message's @everyone is an @here, for those online when it was sent.
func (m *Message) MentionsHere() bool { return m.MentionEveryone && m.Flags&FlagMentionHere != 0 }

// setMentionsHere marks the message's @everyone as an @here.
func (m *Message) setMentionsHere(here bool) {
	m.Flags &^= FlagMentionHere
	if here && m.MentionEveryone {
		m.Flags |= FlagMentionHere
	}
}

// onlyHere reports whether a text that notifies everyone (parseMentions) does so with @here
// alone. Someone who writes both means everyone.
func onlyHere(text string) bool { return !mentionOnlyEveryoneRe.MatchString(text) }

// mentionNotifySet is whose mention badge a new message moves: those it names (named, directly
// or through a role) and, with @everyone or @here, the participants that reaches; never the
// sender, nor anyone who ignores them; nobody at all for a silent one.
func (s *Service) mentionNotifySet(ctx context.Context, m *Message, participants, named []int64) []int64 {
	if m.Silent() {
		return nil
	}
	notify := resolveMentionNotifySet(m.SenderID, participants, named, m.MentionEveryone)
	if m.MentionsHere() {
		notify = s.withoutOffline(ctx, m.ID, notify, named)
	}
	return s.withoutIgnorers(ctx, m.SenderID, m.ID, notify)
}

// pushMentioned is mentionNotifySet as the push queue takes it: @here goes as the people it
// reached, since who is online may have changed by the time a notification is delivered.
func pushMentioned(m *Message, named, notify []int64) (mentioned []int64, everyone bool) {
	if !m.MentionsHere() {
		return named, m.MentionEveryone
	}
	return append(slices.Clone(named), notify...), false
}

// withoutOffline drops from an @here's notify set whoever is not online, unless the message
// also names them. Who was left out is remembered for the message's delete, like
// withoutIgnorers does. A failed lookup leaves the set whole.
func (s *Service) withoutOffline(ctx context.Context, msgID int64, notify, named []int64) []int64 {
	if s.userRepo == nil {
		return notify
	}
	isNamed := idSet(named)
	var ask []int64
	for _, uid := range notify {
		if _, ok := isNamed[uid]; !ok {
			ask = append(ask, uid)
		}
	}
	var offline []int64
	if len(ask) > 0 {
		users, err := s.userRepo.GetByIDs(ctx, ask)
		if err != nil {
			logger.Err("messages", err, map[string]any{"step": "who is here"})
		} else {
			online := map[int64]struct{}{}
			for _, u := range users {
				if u != nil && auth.ToPublicPresence(u.Presence, true).Status != "offline" {
					online[u.ID] = struct{}{}
				}
			}
			for _, uid := range ask {
				if _, ok := online[uid]; !ok {
					offline = append(offline, uid)
				}
			}
		}
	}
	// 0 is nobody: it says that this @here was counted, for when nobody was left out.
	s.rememberUncounted(ctx, msgID, append([]int64{0}, offline...))
	skip := idSet(offline)
	return slices.DeleteFunc(slices.Clone(notify), func(uid int64) bool { _, ok := skip[uid]; return ok })
}

// hereRemembered reports whether it is still known who an @here reached. Past that, its delete
// leaves the badges of those it did not name alone: taking one from somebody who never got it
// would eat a real mention.
func (s *Service) hereRemembered(ctx context.Context, msgID int64) bool {
	if s.redis == nil {
		return false
	}
	n, err := s.redis.Exists(ctx, s.mentionsUncountedKey(msgID)).Result()
	return err == nil && n > 0
}

// rememberUncounted records whose badge a message did not move though it mentions them, for
// its delete (withoutUncounted).
func (s *Service) rememberUncounted(ctx context.Context, msgID int64, userIDs []int64) {
	if s.redis == nil {
		return
	}
	pipe := s.redis.Pipeline()
	for chunk := range slices.Chunk(userIDs, 1000) {
		members := make([]interface{}, len(chunk))
		for i, uid := range chunk {
			members[i] = id.Format(uid)
		}
		pipe.SAdd(ctx, s.mentionsUncountedKey(msgID), members...)
	}
	pipe.Expire(ctx, s.mentionsUncountedKey(msgID), mentionsCountedFor)
	if _, err := pipe.Exec(ctx); err != nil {
		logger.Err("messages", err, map[string]any{"step": "record uncounted mentions"})
	}
}

func idSet(ids []int64) map[int64]struct{} {
	out := make(map[int64]struct{}, len(ids))
	for _, v := range ids {
		out[v] = struct{}{}
	}
	return out
}
