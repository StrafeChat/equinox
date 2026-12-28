package messages

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// getLiveMessage fetches a message and rejects it if it's missing or soft-deleted -
// reacting to (or reading reactions on) a deleted message makes no sense.
func (s *Service) getLiveMessage(ctx context.Context, roomID, msgID int64) (*Message, error) {
	msg, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	if msg == nil || (msg.DeletedAt != nil && !msg.DeletedAt.IsZero()) {
		return nil, ErrMessageNotFound
	}
	return msg, nil
}

// addReactionRow records userID's reaction unless it is already there, enforcing the
// distinct-emoji cap. Returns the rows as they stood before the write and whether a row
// was written. mayStartNew, when set, is consulted only if nobody has reacted with this
// emoji yet - Discord's rule that Add Reactions gates new reactions while joining an
// existing one is open to anyone who can read the message.
func (s *Service) addReactionRow(ctx context.Context, roomID, msgID, userID int64, emoji string, mayStartNew func(context.Context) error) ([]Reaction, bool, error) {
	var existing []Reaction
	var added bool
	err := s.repo.WithReactionWrite(ctx, roomID, msgID, func(ctx context.Context, rows []Reaction) error {
		existing = rows
		distinct := make(map[string]bool, MaxReactionsPerMessage)
		for _, row := range rows {
			if row.Emoji == emoji && row.UserID == userID {
				return nil
			}
			distinct[row.Emoji] = true
		}
		if !distinct[emoji] {
			if mayStartNew != nil {
				if err := mayStartNew(ctx); err != nil {
					return err
				}
			}
			if len(distinct) >= MaxReactionsPerMessage {
				return ErrTooManyReactions
			}
		}
		if err := s.repo.AddReaction(ctx, roomID, msgID, userID, emoji); err != nil {
			return err
		}
		added = true
		return nil
	})
	return existing, added, err
}

// publishReaction sends a reaction event on the room's channel; room is nil when the caller
// has not loaded it (see roomScope).
func (s *Service) publishReaction(ctx context.Context, room *rooms.Room, event string, roomID, msgID, userID int64, emoji string) {
	if s.redis == nil || s.cfg == nil {
		return
	}
	s.publishRoom(ctx, room, roomID, event, map[string]interface{}{
		"room_id":    id.Format(roomID),
		"message_id": id.Format(msgID),
		"user_id":    id.Format(userID),
		"emoji":      emoji,
	})
}

// AddReaction adds userID's reaction to a message and returns the message's full,
// up-to-date reaction summary. Idempotent: reacting twice with the same emoji is a no-op
// that just returns the current state, matching Discord's own PUT semantics.
func (s *Service) AddReaction(ctx context.Context, userID, roomID, msgID int64, rawEmoji string) ([]ReactionSummary, error) {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return nil, err
	}
	// Discord: reacting needs Read Message History; Add Reactions is only required to start a
	// reaction nobody has used on the message yet (checked in addReactionRow). A room hosted
	// elsewhere applies the same rule at its origin.
	room, participants, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory)
	if err != nil {
		return nil, err
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		return s.federator.ReactRemote(ctx, origin, room, userID, msgID, emoji, false)
	}
	if _, err := s.getLiveMessage(ctx, roomID, msgID); err != nil {
		return nil, err
	}
	existing, added, err := s.addReactionRow(ctx, roomID, msgID, userID, emoji, func(ctx context.Context) error {
		return s.checkChannelPerms(ctx, userID, roomID, room, permissions.PermAddReactions)
	})
	if err != nil {
		return nil, err
	}
	if !added {
		return summarize(existing, userID), nil
	}
	s.publishReaction(ctx, room, "MESSAGE_REACTION_ADD", roomID, msgID, userID, emoji)
	if s.federator != nil {
		s.federator.AfterReactionAdded(ctx, roomID, participants, msgID, userID, emoji)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.ReactionChanged(ctx, room, msgID, userID, emoji, nil, true)
	}
	existing = append(existing, Reaction{RoomID: roomID, MessageID: msgID, Emoji: emoji, UserID: userID, CreatedAt: time.Now().UTC()})
	return summarize(existing, userID), nil
}

// RemoveReaction removes userID's own reaction (a no-op if they hadn't reacted with that
// emoji) and returns the message's updated reaction summary.
func (s *Service) RemoveReaction(ctx context.Context, userID, roomID, msgID int64, rawEmoji string) ([]ReactionSummary, error) {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return nil, err
	}
	room, participants, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom)
	if err != nil {
		return nil, err
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		return s.federator.ReactRemote(ctx, origin, room, userID, msgID, emoji, true)
	}
	if _, err := s.getLiveMessage(ctx, roomID, msgID); err != nil {
		return nil, err
	}
	removed, err := s.repo.RemoveReaction(ctx, roomID, msgID, userID, emoji)
	if err != nil {
		return nil, err
	}
	if !removed {
		return s.Reactions(ctx, userID, roomID, msgID)
	}
	s.publishReaction(ctx, room, "MESSAGE_REACTION_REMOVE", roomID, msgID, userID, emoji)
	if s.federator != nil {
		s.federator.AfterReactionRemoved(ctx, roomID, participants, msgID, userID, emoji)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.ReactionChanged(ctx, room, msgID, userID, emoji, nil, false)
	}
	remaining, err := s.repo.ListReactions(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	return summarize(remaining, userID), nil
}

// AddReactionFederated applies a reaction relayed by another instance. The caller has
// already checked the reactor is a participant, and a PM or group has no channel
// permissions to consult; the cap, idempotency and gateway event match a local reaction.
// Nothing relays back.
func (s *Service) AddReactionFederated(ctx context.Context, roomID, msgID, userID int64, rawEmoji string) error {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return err
	}
	if _, err := s.getLiveMessage(ctx, roomID, msgID); err != nil {
		return err
	}
	_, added, err := s.addReactionRow(ctx, roomID, msgID, userID, emoji, nil)
	if err != nil {
		return err
	}
	if added {
		s.publishReaction(ctx, nil, "MESSAGE_REACTION_ADD", roomID, msgID, userID, emoji)
	}
	return nil
}

// RemoveReactionFederated applies a reaction withdrawal relayed by another instance.
func (s *Service) RemoveReactionFederated(ctx context.Context, roomID, msgID, userID int64, rawEmoji string) error {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return err
	}
	if _, err := s.getLiveMessage(ctx, roomID, msgID); err != nil {
		return err
	}
	if removed, err := s.repo.RemoveReaction(ctx, roomID, msgID, userID, emoji); err != nil || !removed {
		return err
	}
	s.publishReaction(ctx, nil, "MESSAGE_REACTION_REMOVE", roomID, msgID, userID, emoji)
	return nil
}

// Reactions returns one message's reaction summary as userID would see it (its own "me"
// flags). Used by GET .../messages/:msg_id.
func (s *Service) Reactions(ctx context.Context, userID, roomID, msgID int64) ([]ReactionSummary, error) {
	rows, err := s.repo.ListReactions(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	return summarize(rows, userID), nil
}

// ReactionsForMessages batches Reactions across a whole page of history (GET .../messages).
func (s *Service) ReactionsForMessages(ctx context.Context, roomID int64, messageIDs []int64, viewerID int64) (map[int64][]ReactionSummary, error) {
	byMsg, err := s.repo.ListReactionsForMessages(ctx, roomID, messageIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[int64][]ReactionSummary, len(byMsg))
	for mid, rows := range byMsg {
		out[mid] = summarize(rows, viewerID)
	}
	return out, nil
}

// ListReactors returns the profiles of everyone who reacted to a message with a specific
// emoji - the "N, M and 3 others reacted with 👍" tooltip.
func (s *Service) ListReactors(ctx context.Context, userID, roomID, msgID int64, rawEmoji string) ([]*auth.User, error) {
	list, _, err := s.ListReactorsWithPuppets(ctx, userID, roomID, msgID, rawEmoji)
	return list, err
}

// ListReactorsWithPuppets is ListReactors with the bridged people among the reactors named:
// their entries are bot-flagged users with the puppet's id and name, and the map says which.
func (s *Service) ListReactorsWithPuppets(ctx context.Context, userID, roomID, msgID int64, rawEmoji string) ([]*auth.User, map[int64]PuppetRef, error) {
	emoji, err := ValidateReactionEmoji(rawEmoji)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory); err != nil {
		return nil, nil, err
	}
	rows, err := s.repo.ListReactions(ctx, roomID, msgID)
	if err != nil {
		return nil, nil, err
	}
	var reactorIDs []int64
	for _, r := range rows {
		if r.Emoji == emoji {
			reactorIDs = append(reactorIDs, r.UserID)
		}
	}
	if len(reactorIDs) == 0 || s.userRepo == nil {
		return nil, nil, nil
	}
	users, err := s.userRepo.GetByIDs(ctx, reactorIDs)
	if err != nil {
		return nil, nil, err
	}
	list, puppets := s.puppetUsers(ctx, reactorUsers(reactorIDs, users))
	return list, puppets, nil
}

// reactorUsers pairs each reactor id with its account, in order. A reaction outlives its
// account: an id with no row (deleted here) becomes a deleted placeholder, so the list never
// carries a null and a reactor never takes the name of whoever registers it next.
func reactorUsers(ids []int64, users []*auth.User) []*auth.User {
	out := make([]*auth.User, len(ids))
	now := time.Now().UTC()
	for i, uid := range ids {
		if i < len(users) && users[i] != nil {
			out[i] = users[i]
			continue
		}
		out[i] = &auth.User{ID: uid, DeletedAt: &now}
	}
	return out
}
