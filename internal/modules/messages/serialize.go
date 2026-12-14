package messages

import (
	"context"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Embedding users in message payloads (Discord's model).
//
// A message carries only `sender_id` / `mentions` (ids). The client resolves those against its
// cached member list, which fails for anyone it never cached - someone who left, a bot, an
// uncached member in a large space - and renders "Unknown" with no avatar. Discord avoids this
// by embedding the author (and mentioned users) as full objects on the message itself.
//
// So the serializers here *add* `author`, `mention_users` and, for a reply, `referenced_message`
// alongside the existing id fields (which stay, so nothing already reading them breaks). The
// embedded user object uses the exact same keys the client already parses for room participants
// and space members, and is federation-aware - a shadow row's home_domain/origin_id come through,
// so a remote sender resolves too. Everything is best-effort: a lookup miss simply omits the
// embed and the client falls back to its id-based resolution, so this can never regress a
// message that would otherwise have rendered.

// publicUserJSON is the embedded user object - mirrors rooms.participantOf / the space member
// list shape so the client's existing participant parsing handles it unchanged.
func (s *Service) publicUserJSON(u *auth.User) map[string]interface{} {
	m := map[string]interface{}{
		"id":           id.Format(u.ID),
		"username":     u.Username,
		"display_name": u.DisplayName,
		"avatar":       u.Avatar,
		"banner":       u.Banner,
		"bio":          u.Bio,
		"about_me":     u.AboutMe,
		"bot":          u.Bot,
		"system":       u.System,
		"public_flags": auth.PublicFlags(u),
		"presence":     auth.ToPublicPresence(u.Presence, true),
	}
	auth.MergeProfilePublicExtras(m, u)
	if local := s.localDomain(); local != "" {
		m["home_domain"] = local
		if u.IsRemote() {
			m["home_domain"] = u.HomeDomain
		}
		m["origin_id"] = id.Format(u.OriginID())
	}
	return m
}

func (s *Service) localDomain() string {
	if s.cfg == nil {
		return ""
	}
	return s.cfg.Federation.Domain
}

// userObjects batch-fetches the embedded user objects for a set of ids (deduped), one
// cache-backed GetByIDs, returning id -> object. Shadow rows resolve here too, so federated
// senders get embedded like local ones.
func (s *Service) userObjects(ctx context.Context, ids []int64) map[int64]map[string]interface{} {
	out := make(map[int64]map[string]interface{})
	if s.userRepo == nil || len(ids) == 0 {
		return out
	}
	seen := make(map[int64]struct{}, len(ids))
	uniq := make([]int64, 0, len(ids))
	for _, uid := range ids {
		if uid == 0 {
			continue
		}
		if _, ok := seen[uid]; ok {
			continue
		}
		seen[uid] = struct{}{}
		uniq = append(uniq, uid)
	}
	if len(uniq) == 0 {
		return out
	}
	users, err := s.userRepo.GetByIDs(ctx, uniq)
	if err != nil {
		// A failed read is not a deletion: embed nothing rather than a placeholder.
		return out
	}
	byID := make(map[int64]*auth.User, len(users))
	for _, u := range users {
		if u != nil {
			byID[u.ID] = u
		}
	}
	for _, uid := range uniq {
		u := byID[uid]
		switch {
		case u == nil:
			// The row is gone: an account an instance administrator deleted (ids are never
			// reused). Its messages stay and render as Deleted User.
			out[uid] = s.deletedUserJSON(uid, nil)
		case u.IsDeleted():
			out[uid] = s.deletedUserJSON(uid, u)
		default:
			out[uid] = s.publicUserJSON(u)
		}
	}
	return out
}

// deletedUserJSON is the author/mention object of an account that no longer exists: the
// id, "deleted": true and every name empty - so no client can show it as, or resolve a
// mention to, whoever registers the name next. A tombstoned shadow keeps its federated
// identity (home_domain/origin_id); a deleted local account is this instance's.
func (s *Service) deletedUserJSON(userID int64, shadow *auth.User) map[string]interface{} {
	m := map[string]interface{}{
		"id":           id.Format(userID),
		"username":     "",
		"display_name": "",
		"avatar":       "",
		"bot":          false,
		"system":       false,
		"deleted":      true,
	}
	if local := s.localDomain(); local != "" {
		m["home_domain"] = local
		m["origin_id"] = id.Format(userID)
		if shadow.IsRemote() {
			m["home_domain"] = shadow.HomeDomain
			m["origin_id"] = id.Format(shadow.OriginID())
		}
	}
	return m
}

// embedUsers layers `author` and `mention_users` onto a base message map from a prefetched pool.
// A webhook message's author is the webhook as it posted (webhookAuthorJSON), never a user.
func (s *Service) embedUsers(out map[string]interface{}, m *Message, pool map[int64]map[string]interface{}) {
	if m.IsWebhookMessage() {
		out["author"] = s.webhookAuthorJSON(m)
	} else if q := m.Masquerade(); q != nil && q.Kind == MasqueradeBridge && m.WebhookID != nil {
		// A bridged message: the author is the bridged person (old clients render it with a
		// BOT tag), and the driving bot is the masquerade's `via`.
		out["author"] = s.bridgeAuthorJSON(m, q)
		if mq, ok := out["masquerade"].(map[string]interface{}); ok {
			if a, ok := pool[m.SenderID]; ok {
				mq["via"] = a
			}
		}
	} else if a, ok := pool[m.SenderID]; ok {
		out["author"] = a
	}
	if len(m.Mentions) > 0 {
		mu := make([]map[string]interface{}, 0, len(m.Mentions))
		for _, mid := range m.Mentions {
			if a, ok := pool[mid]; ok {
				mu = append(mu, a)
			}
		}
		if len(mu) > 0 {
			out["mention_users"] = mu
		}
	}
}

// referencedMessage fetches the (non-deleted) message a reply points at, within the same room.
func (s *Service) referencedMessage(ctx context.Context, m *Message) *Message {
	if m.ReplyToID == nil {
		return nil
	}
	ref, err := s.repo.GetByID(ctx, m.RoomID, *m.ReplyToID)
	if err != nil || ref == nil || (ref.DeletedAt != nil && !ref.DeletedAt.IsZero()) {
		return nil
	}
	return ref
}

// referencedMessageJSON builds the embedded `referenced_message` (one level deep - the quoted
// message never carries its own referenced_message), with its own author embedded.
func (s *Service) referencedMessageJSON(ctx context.Context, m *Message) map[string]interface{} {
	ref := s.referencedMessage(ctx, m)
	if ref == nil {
		return nil
	}
	rj := map[string]interface{}(s.messageToJSON(ref, nil))
	s.embedUsers(rj, ref, s.userObjects(ctx, append([]int64{senderUserID(ref)}, ref.Mentions...)))
	return rj
}

// MessageJSON serializes one message with author / mentioned users / referenced message embedded.
func (s *Service) MessageJSON(ctx context.Context, m *Message, reactions []ReactionSummary) map[string]interface{} {
	out := map[string]interface{}(s.messageToJSON(m, reactions))
	s.embedUsers(out, m, s.userObjects(ctx, append([]int64{senderUserID(m)}, m.Mentions...)))
	if ref := s.referencedMessageJSON(ctx, m); ref != nil {
		out["referenced_message"] = ref
	}
	return out
}

// MessagesJSON serializes a page of messages, batching the author/mention lookup into a single
// GetByIDs (referenced messages' authors folded in), so a history page is a couple of lookups
// rather than one per row.
func (s *Service) MessagesJSON(ctx context.Context, msgs []Message, reactionsByMsg map[int64][]ReactionSummary) []map[string]interface{} {
	ids := make([]int64, 0, len(msgs)*2)
	for i := range msgs {
		ids = append(ids, senderUserID(&msgs[i]))
		ids = append(ids, msgs[i].Mentions...)
	}
	// Batch-fetch all distinct reply targets per room (one GetByIDs per room instead of N+1
	// sequential GetByID calls), and fold their senders into the same user id batch.
	refIDsByRoom := make(map[int64][]int64)
	seenRef := make(map[int64]struct{})
	for i := range msgs {
		if msgs[i].ReplyToID == nil {
			continue
		}
		rid := *msgs[i].ReplyToID
		if _, ok := seenRef[rid]; ok {
			continue
		}
		seenRef[rid] = struct{}{}
		refIDsByRoom[msgs[i].RoomID] = append(refIDsByRoom[msgs[i].RoomID], rid)
	}
	refs := make(map[int64]*Message, len(seenRef))
	for roomID, batchIDs := range refIDsByRoom {
		fetched, err := s.repo.GetByIDs(ctx, roomID, batchIDs)
		if err != nil {
			continue
		}
		for i := range fetched {
			ref := fetched[i]
			if ref.DeletedAt != nil && !ref.DeletedAt.IsZero() {
				continue
			}
			refs[ref.ID] = &ref
			ids = append(ids, senderUserID(&ref))
			ids = append(ids, ref.Mentions...)
		}
	}
	pool := s.userObjects(ctx, ids)
	out := make([]map[string]interface{}, len(msgs))
	for i := range msgs {
		row := map[string]interface{}(s.messageToJSON(&msgs[i], reactionsByMsg[msgs[i].ID]))
		s.embedUsers(row, &msgs[i], pool)
		if msgs[i].ReplyToID != nil {
			if ref := refs[*msgs[i].ReplyToID]; ref != nil {
				rj := map[string]interface{}(s.messageToJSON(ref, nil))
				s.embedUsers(rj, ref, pool)
				row["referenced_message"] = rj
			}
		}
		out[i] = row
	}
	return out
}

// messageEventPayloadEnriched is messageEventPayload plus the embedded author / mention users /
// referenced message, for the realtime MESSAGE_CREATE / MESSAGE_UPDATE frames.
func (s *Service) messageEventPayloadEnriched(ctx context.Context, m *Message) map[string]interface{} {
	out := s.messageEventPayload(m)
	s.embedUsers(out, m, s.userObjects(ctx, append([]int64{senderUserID(m)}, m.Mentions...)))
	if ref := s.referencedMessageJSON(ctx, m); ref != nil {
		out["referenced_message"] = ref
	}
	return out
}
