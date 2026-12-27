package messages

import (
	"context"

	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// ValidateFederatedBody runs before translating a peer's text and again against the
// local room before writing. History reads can serve a message without writing it. clear says it
// is a bot's, of the kind an encrypted room keeps as plaintext (answer.go).
func ValidateFederatedBody(room *rooms.Room, plaintext, ciphertext, systemType string, clear bool) error {
	if room == nil {
		return ErrRoomNotFound
	}
	if clear && room.SpaceID != nil && systemType == "" {
		if ciphertext != "" {
			return ErrInvalidInput
		}
		return nil
	}
	if strayBody(roomE2EEOff(room), plaintext, ciphertext) {
		return ErrInvalidInput
	}
	if roomE2EEOff(room) {
		return nil
	}
	if systemType == "" {
		if ciphertext == "" {
			return ErrInvalidInput
		}
		return nil
	}
	// A notice has no message body. Only the kinds posted locally in this
	// kind of room can take the place of an encrypted message.
	if ciphertext != "" {
		return ErrInvalidInput
	}
	switch systemType {
	case SystemMessagePinned:
		return nil
	case "call_started", "call_ended":
		if room.Type == rooms.TypePM || room.Type == rooms.TypeGroupPM {
			return nil
		}
	case "member_added", "member_left", "member_removed", "room_renamed":
		if room.Type == rooms.TypeGroupPM {
			return nil
		}
	case spaces.SystemMemberJoin, spaces.SystemMemberLeave, spaces.SystemBirthday, "thread_created", "thread_renamed":
		if room.SpaceID != nil {
			return nil
		}
	}
	return ErrInvalidInput
}

// ValidateFederatedMessage also checks the metadata that travels outside the body.
func ValidateFederatedMessage(room *rooms.Room, m *Message) error {
	if err := ValidateFederatedBody(room, m.Plaintext, m.Ciphertext, m.SystemType, m.IsAnswer()); err != nil {
		return err
	}
	if roomE2EEOff(room) {
		return nil
	}
	files := m.Attachments()
	if m.IsAnswer() {
		if m.SenderID == 0 || len(files) != 0 || m.SystemPayload != "" || m.SnapshotJSON != "" || m.MasqueradeJSON != "" {
			return ErrInvalidInput
		}
		return nil
	}
	if m.SystemType != "" {
		if m.SenderID != 0 || len(files) != 0 || m.MentionEveryone || len(m.Mentions)+len(m.MentionRoles) != 0 {
			return ErrInvalidInput
		}
	} else if m.SenderID == 0 || m.SystemPayload != "" {
		return ErrInvalidInput
	}
	if m.SnapshotJSON != "" || m.InteractionJSON != "" || m.WebhookID != nil || m.MasqueradeJSON != "" {
		return ErrInvalidInput
	}
	return validateEncryptedFiles(files)
}

func validateEncryptedFiles(files []Attachment) error {
	for _, a := range files {
		if !a.Encrypted || a.Filename != "" || a.ContentType != "" || a.Width != 0 || a.Height != 0 {
			return ErrInvalidInput
		}
	}
	return nil
}

func (s *Service) federatedRoom(ctx context.Context, roomID int64) (*rooms.Room, error) {
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrRoomNotFound
	}
	return room, nil
}
