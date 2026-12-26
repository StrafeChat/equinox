package messages

import (
	"context"
	"errors"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/stargate"
)

// Bots in end-to-end encrypted rooms. A bot never gets a room key, so it reads nothing people
// write there, and it says nothing of its own accord. People can still use its commands and
// buttons, and what it answers is kept in the clear, marked by FlagAnswer: the bot and this
// server knew the text already, and clients show that it is not encrypted. No other message is
// ever stored in the clear in such a room, and no bot is shown another bot's answers.

var (
	// ErrBotEncrypted: a bot writing in an end-to-end encrypted room, other than to answer.
	ErrBotEncrypted = errors.New("in an end-to-end encrypted room a bot can only answer commands, buttons and forms")
	// ErrAnswerFiles: files with such an answer. Files there are encrypted, and a bot cannot.
	ErrAnswerFiles = errors.New("an answer in an end-to-end encrypted room cannot have attachments")
)

// IsAnswer: a bot's answer to an interaction.
func (m *Message) IsAnswer() bool { return m.Flags&FlagAnswer != 0 && m.WebhookID == nil }

// Encrypted reports whether what people write in the room is end-to-end encrypted.
func Encrypted(room *rooms.Room) bool { return room == nil || !roomE2EEOff(room) }

// inClear reports whether the room keeps m as plaintext.
func inClear(room *rooms.Room, m *Message) bool { return roomE2EEOff(room) || m.IsAnswer() }

// ClearEdit reports whether an edit of m is plaintext: in an encrypted room, when a bot wrote it
// and it is in the clear already.
func (s *Service) ClearEdit(ctx context.Context, room *rooms.Room, m *Message) bool {
	if roomE2EEOff(room) {
		return true
	}
	return m != nil && room.SpaceID != nil && m.Ciphertext == "" && m.WebhookID == nil && m.SenderID != 0 && s.requireBot(ctx, m.SenderID) == nil
}

// HideFromBot takes out of messages in room, as JSON, what the bot reading them may not know: in
// an encrypted room, what anyone but the bot said in the clear. That is the answers of other bots
// and what was written before encryption was turned on.
func (s *Service) HideFromBot(ctx context.Context, reader *auth.User, roomID int64, rows ...map[string]interface{}) error {
	if reader == nil || !reader.Bot || len(rows) == 0 {
		return nil
	}
	room, err := s.rooms.GetByID(ctx, roomID)
	if err != nil {
		return err
	}
	if room != nil && roomE2EEOff(room) {
		return nil
	}
	for _, row := range rows {
		stargate.HideText(row, id.Format(reader.ID))
	}
	return nil
}
