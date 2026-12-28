package messages

import (
	"context"

	"github.com/StrafeChat/equinox/internal/modules/push"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// notificationParticipants expands a space room only for a mass mention or
// push delivery. Direct and role mentions already name their recipients.
// Call after a successful write and after any thread membership changes.
func (s *Service) notificationParticipants(ctx context.Context, room *rooms.Room, m *Message, participants []int64) []int64 {
	if room.SpaceID == nil {
		return participants
	}
	needsPush := m.SenderID != 0 && m.SystemType == "" && s.redis != nil && push.Producing()
	if m.Silent() || (!m.MentionEveryone && !needsPush) {
		return nil
	}
	if room.Type == rooms.TypeThread {
		// Even a caller with a full space roster must use the thread's own members.
		participants = nil
	}
	return s.spaceParticipants(ctx, room, participants)
}

// pushMessage queues push notifications for a new message (push.EnqueueMessage decides
// who has a device to notify; the delivery workers decide who wants it). mentioned is
// everyone the message mentions directly or through a role, or reached with an @here;
// everyone an @everyone that was allowed to notify (pushMentioned).
func (s *Service) pushMessage(ctx context.Context, room *rooms.Room, m *Message, participants, mentioned []int64, everyone bool, attachments int) {
	if s.redis == nil || m.SystemType != "" {
		return
	}
	ev := pushEvent(room, m)
	ev.Attachments, ev.Mentioned, ev.Everyone = attachments, mentioned, everyone
	push.EnqueueMessage(ctx, s.redis, ev, participants)
}

// PushReminder notifies a person's own devices about a message they asked to be reminded of
// (the saved module), if they can still read it.
func (s *Service) PushReminder(ctx context.Context, userID, roomID, msgID int64) error {
	if s.redis == nil || len(push.Subscribed(ctx, s.redis, []int64{userID}, 0)) == 0 {
		return nil
	}
	m, _, err := s.Get(ctx, userID, roomID, msgID)
	if err != nil {
		return err
	}
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil || room == nil {
		return err
	}
	ev := pushEvent(room, m)
	ev.Attachments = len(m.Attachments())
	push.EnqueueReminder(ctx, s.redis, ev, userID)
	return nil
}

// CheckReadable errors unless the message exists and userID may read it.
func (s *Service) CheckReadable(ctx context.Context, userID, roomID, msgID int64) error {
	_, _, err := s.Get(ctx, userID, roomID, msgID)
	return err
}

// pushEvent is a message as the push queue takes it, without whom it notifies.
func pushEvent(room *rooms.Room, m *Message) push.Message {
	e2ee := !inClear(room, m)
	ev := push.Message{
		RoomID: room.ID, RoomType: room.Type, E2EE: e2ee,
		ID: m.ID, SenderID: m.SenderID, CreatedAt: m.CreatedAt,
	}
	if room.SpaceID != nil {
		ev.SpaceID = *room.SpaceID
	}
	if m.IsWebhookMessage() {
		ev.SenderName = "Webhook"
		if q := m.Masquerade(); q != nil && q.Name != "" {
			ev.SenderName = q.Name
		}
	} else if q := m.Masquerade(); q != nil && q.Kind == MasqueradeBridge {
		// "Alice (Discord)": the bridged person, never the bot that relayed them.
		ev.SenderName = q.Name + " (" + PlatformLabel(q.Platform, q.PlatformName) + ")"
	}
	if !e2ee {
		ev.Text = m.Plaintext
		if ev.Text == "" {
			// A bot's embed-only message reads as its first embed.
			ev.Text = embedPushText(m.Embeds())
		}
	}
	return ev
}

// pushFederated reuses the validated room and the same recipients used for
// mentions. EnqueueMessage filters subscribers once, as on a local send.
func (s *Service) pushFederated(ctx context.Context, room *rooms.Room, participants []int64, m *Message, mentioned []int64, everyone bool) {
	if s.redis == nil || m.SenderID == 0 || m.SystemType != "" {
		return
	}
	// A local member's own message in a mirrored room comes back through here.
	if push.NotificationShowing(ctx, s.redis, m.SenderID, room.ID) {
		s.pushRead(ctx, m.SenderID, room, m.ID)
	}
	s.pushMessage(ctx, room, m, participants, mentioned, everyone, len(m.Attachments()))
}

// pushRead clears the room's notifications on the sender's other devices: writing in a
// room reads it (see the read-cursor advance in create).
func (s *Service) pushRead(ctx context.Context, userID int64, room *rooms.Room, msgID int64) {
	if s.redis == nil {
		return
	}
	var spaceID int64
	if room.SpaceID != nil {
		spaceID = *room.SpaceID
	}
	push.EnqueueRead(ctx, s.redis, userID, room.ID, room.Type, spaceID, msgID)
}
