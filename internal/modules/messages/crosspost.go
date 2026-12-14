package messages

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Published copies (Discord's crossposts): what an announcement room's Publish posts in each
// room that follows it, through that room's follower webhook (internal/modules/announcements
// decides who follows and when; this file writes the messages). A copy is a webhook message
// with masquerade kind "follow" (the source space's name and icon, "#room" as its via), the
// original's text with its mentions flattened to names, its embeds and its files (the same
// URLs: files are not duplicated), FlagIsCrosspost and a reference to the original. It
// notifies nobody: the mentions were the source space's. An edit of the original rewrites
// every copy and a delete deletes them - the author keeps control of their words.

// MasqueradeFollow is the masquerade kind of a published copy.
const MasqueradeFollow = "follow"

// SystemMessageRoomFollowed is the notice posted in a room that starts following an
// announcement room; its payload is {"actor_id", "space_name", "room_name"}.
const SystemMessageRoomFollowed = "room_followed"

// AnnouncementHooks is what an announcement room's published message tells the announcements
// module when it changes. Set by the routes; nil leaves copies alone (tests).
type AnnouncementHooks interface {
	PublishedEdited(ctx context.Context, room *rooms.Room, m *Message)
	PublishedDeleted(ctx context.Context, room *rooms.Room, m *Message)
}

// SetAnnouncementHooks wires the announcements module in.
func (s *Service) SetAnnouncementHooks(h AnnouncementHooks) { s.announce = h }

// ErrNotPublishable: not a message Publish can send (a system notice, a deleted one, a copy).
var ErrNotPublishable = errors.New("this message cannot be published")

// Copy is one published copy to post through a follower webhook.
type Copy struct {
	WebhookID   int64
	RoomID      int64
	Content     string
	Embeds      []Embed
	Attachments []Attachment
	// Masquerade names the source: its space's name and icon; WebhookName is "#room".
	Masquerade Masquerade
	Reference  Reference
}

// CreateCopy posts a published copy. The room rules of a webhook send apply (a plaintext
// space text room hosted here); there are no mentions to count and nothing to claim.
func (s *Service) CreateCopy(ctx context.Context, in *Copy) (*Message, error) {
	if in == nil || in.WebhookID == 0 {
		return nil, ErrInvalidInput
	}
	room, err := s.WebhookRoomOK(ctx, in.RoomID)
	if err != nil {
		return nil, err
	}
	content := truncateRunes(in.Content, MaxPlaintextRunes)
	if strings.TrimSpace(content) == "" && len(in.Attachments) == 0 && len(in.Embeds) == 0 {
		return nil, ErrEmptyMessage
	}
	participants := s.spaceParticipants(ctx, room, nil)
	webhookID := in.WebhookID
	m := &Message{
		RoomID:    room.ID,
		ID:        id.Next(),
		SenderID:  webhookID,
		WebhookID: &webhookID,
		Plaintext: content,
		Flags:     FlagIsCrosspost,
	}
	mq := in.Masquerade
	mq.Kind = MasqueradeFollow
	m.SetMasquerade(&mq)
	m.SetAttachments(in.Attachments)
	m.SetEmbeds(in.Embeds)
	ref := in.Reference
	ref.Type = RefTypeDefault
	m.SetReference(&ref)
	if err := s.repo.Create(ctx, m); err != nil {
		return nil, err
	}
	_ = s.rooms.UpdateLastMessageID(ctx, room.ID, lastMessageParticipants(room, participants), m.ID)
	s.pushMessage(ctx, room, m, participants, nil, false, len(in.Attachments))
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_CREATE", s.messageEventPayloadEnriched(ctx, m))
	}
	if s.federator != nil {
		s.federator.AfterMessageCreated(ctx, room.ID, participants, m)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageCreated(ctx, room, m)
	}
	return m, nil
}

// UpdateCopy rewrites a published copy after its original was edited.
func (s *Service) UpdateCopy(ctx context.Context, webhookID, roomID, msgID int64, content string, embeds []Embed) error {
	room, m, err := s.webhookMessage(ctx, webhookID, roomID, msgID)
	if err != nil {
		return err
	}
	updated := *m
	updated.Plaintext = truncateRunes(content, MaxPlaintextRunes)
	updated.SetEmbeds(embeds)
	updated.Mentions, updated.MentionRoles, updated.MentionEveryone = nil, nil, false
	if err := s.repo.UpdateWebhookMessage(ctx, &updated); err != nil {
		return err
	}
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_UPDATE", s.messageEventPayloadEnriched(ctx, &updated))
	}
	if s.federator != nil {
		s.federator.AfterMessageEdited(ctx, room.ID, nil, &updated)
	}
	if s.bridgeFeed != nil {
		s.bridgeFeed.MessageUpdated(ctx, room, &updated)
	}
	return nil
}

// DeleteCopy deletes a published copy after its original was deleted (or its follow ended
// while it was being written). The files are the original's, never deleted from here.
func (s *Service) DeleteCopy(ctx context.Context, webhookID, roomID, msgID int64) error {
	room, m, err := s.webhookMessage(ctx, webhookID, roomID, msgID)
	if err != nil {
		if errors.Is(err, ErrMessageNotFound) {
			return nil
		}
		return err
	}
	m.SetAttachments(nil) // not ours: removeMessage must not look for them in this room
	return s.removeMessage(ctx, room, room.ID, nil, m, 0)
}

// PublishableMessage loads a message of an announcement room that Publish may send, with the
// room; ErrNotPublishable for a notice, a copy, a forward or a deleted one.
func (s *Service) PublishableMessage(ctx context.Context, roomID, msgID int64) (*rooms.Room, *Message, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, nil, err
	}
	if room == nil {
		return nil, nil, ErrRoomNotFound
	}
	m, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil {
		return nil, nil, err
	}
	if m == nil || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return nil, nil, ErrMessageNotFound
	}
	if m.SystemType != "" || m.Ciphertext != "" || m.Flags&(FlagIsCrosspost|FlagHasSnapshot) != 0 {
		return nil, nil, ErrNotPublishable
	}
	return room, m, nil
}

// MarkPublished sets FlagPublished on a message and tells the room (MESSAGE_UPDATE) and its
// other instances. Returns the message as it is now.
func (s *Service) MarkPublished(ctx context.Context, room *rooms.Room, m *Message) (*Message, error) {
	if m.Flags&FlagPublished != 0 {
		return m, nil
	}
	flags := CleanFlags(m.Flags | FlagPublished)
	if err := s.repo.SetFlags(ctx, m.RoomID, m.ID, flags); err != nil {
		return nil, err
	}
	m.Flags = flags
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_UPDATE", s.messageEventPayloadEnriched(ctx, m))
	}
	if s.federator != nil {
		s.federator.AfterMessageEdited(ctx, room.ID, nil, m)
	}
	return m, nil
}

// SetFlagsFederated applies a flag change the origin relayed (a message was published).
func (s *Service) SetFlagsFederated(ctx context.Context, roomID, msgID int64, flags int) error {
	m, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil || m == nil {
		return err
	}
	flags = CleanFlags(flags)
	if m.Flags == flags {
		return nil
	}
	if err := s.repo.SetFlags(ctx, roomID, msgID, flags); err != nil {
		return err
	}
	m.Flags = flags
	if room, err := s.rooms.GetByID(ctx, roomID); err == nil && room != nil && s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, roomID, "MESSAGE_UPDATE", s.messageEventPayloadEnriched(ctx, m))
	}
	return nil
}

// PostFollowNotice posts the "X followed #room from Space" notice in the room that now
// follows (Discord's CHANNEL_FOLLOW_ADD).
func (s *Service) PostFollowNotice(ctx context.Context, roomID, actorID int64, spaceName, roomName string) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return
	}
	payload, _ := json.Marshal(map[string]string{"actor_id": id.Format(actorID), "space_name": spaceName, "room_name": roomName})
	notice := &Message{RoomID: room.ID, ID: id.Next(), SystemType: SystemMessageRoomFollowed, SystemPayload: string(payload)}
	if err := s.repo.Create(ctx, notice); err != nil {
		return
	}
	fanout := s.spaceParticipants(ctx, room, nil)
	_ = s.rooms.UpdateLastMessageID(ctx, room.ID, lastMessageParticipants(room, fanout), notice.ID)
	if s.redis != nil && s.cfg != nil {
		s.publishRoom(ctx, room, room.ID, "MESSAGE_CREATE", s.messageEventPayload(notice))
	}
	if s.federator != nil {
		s.federator.AfterMessageCreated(ctx, room.ID, nil, notice)
	}
}

// publishedEdited / publishedDeleted tell the announcements module about an edit or delete of a published
// message in a room hosted here.
func (s *Service) publishedEdited(ctx context.Context, room *rooms.Room, m *Message) {
	if s.announce != nil && m != nil && m.Flags&FlagPublished != 0 && room.IsAnnouncement() {
		s.announce.PublishedEdited(ctx, room, m)
	}
}

func (s *Service) publishedDeleted(ctx context.Context, room *rooms.Room, m *Message) {
	if s.announce != nil && m != nil && m.Flags&FlagPublished != 0 {
		s.announce.PublishedDeleted(ctx, room, m)
	}
}
