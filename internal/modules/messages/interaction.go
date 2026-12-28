package messages

import (
	"context"
	"encoding/json"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// Interaction is the command a bot's message answers (commands module): who used what. It is
// set by the instance the bot runs on, never by the bot. Type 0 is something else a person did
// with the bot, a button pressed say, which the message does not mention.
type Interaction struct {
	ID     int64  `json:"id,string"`
	Type   int    `json:"type"` // the command's type
	Name   string `json:"name"`
	UserID int64  `json:"user_id,string"`
	// Ticket is the word of the person's home that they did, for a space hosted elsewhere.
	Ticket string `json:"-"`
}

// Interaction decodes the command the message answers, nil when it answers none.
func (m *Message) Interaction() *Interaction {
	if m == nil || m.InteractionJSON == "" {
		return nil
	}
	var in Interaction
	if json.Unmarshal([]byte(m.InteractionJSON), &in) != nil || in.UserID == 0 {
		return nil
	}
	return &in
}

// SetInteraction stores it (nil for none).
func (m *Message) SetInteraction(in *Interaction) {
	m.InteractionJSON = ""
	m.Flags &^= FlagAnswer
	if in != nil {
		m.Flags |= FlagAnswer
	}
	if in != nil && in.Type != 0 {
		if b, err := json.Marshal(in); err == nil {
			m.InteractionJSON = string(b)
		}
	}
}

func addInteractionFields(out map[string]interface{}, m *Message) {
	if in := m.Interaction(); in != nil {
		out["interaction"] = map[string]interface{}{
			"id": id.Format(in.ID), "type": in.Type, "name": in.Name, "user_id": id.Format(in.UserID),
		}
	}
}

// messageUserIDs is every account embedded in a message's JSON (embedUsers).
func messageUserIDs(m *Message) []int64 {
	out := append([]int64{senderUserID(m)}, m.Mentions...)
	if in := m.Interaction(); in != nil {
		out = append(out, in.UserID)
	}
	return out
}

// CheckCommandRoom is the room, when the person may send a message there now: what using a bot's
// command needs. The other limits on sending (slowmode, automod) are about what people write.
//
// press is using what a bot's message offers instead: whoever reads the message may, in an
// announcement room or before a moderator has vouched for them too - that is where a bot asks
// people to agree to the rules or pick a role.
func (s *Service) CheckCommandRoom(ctx context.Context, userID, roomID int64, press bool) (*rooms.Room, []int64, error) {
	need := []int64{permissions.PermViewRoom, permissions.PermSendMessages}
	if press {
		need[1] = permissions.PermReadMessageHistory
	}
	room, participants, err := s.authorize(ctx, userID, roomID, need...)
	if err != nil {
		return nil, nil, err
	}
	// A PM with a bot is in the clear; one still marked encrypted is from before that.
	if room.SpaceID == nil && !roomE2EEOff(room) {
		return nil, nil, ErrEncryptionChanged
	}
	if err := s.checkPMRecipient(ctx, userID, room, participants); err != nil {
		return nil, nil, err
	}
	if press {
		return room, participants, s.refuseTimedOut(ctx, userID, room)
	}
	if err := s.enforceVerificationLevel(ctx, userID, s.sendPolicy(ctx, userID, roomID, room)); err != nil {
		return nil, nil, err
	}
	return room, participants, nil
}

// CheckAnswer refuses what no message of a bot in the room may be, for an answer that will not
// be stored, and readies its embeds.
// partial is a change to one, which may leave the text and embeds out.
func (s *Service) CheckAnswer(ctx context.Context, botID, roomID int64, in *CreateMessageInput, partial bool) (*Message, error) {
	if err := validateContent(in.Plaintext, ""); err != nil {
		return nil, err
	}
	if !partial && in.Plaintext == "" && len(in.Embeds.List) == 0 {
		return nil, ErrInvalidInput
	}
	if _, _, err := s.authorize(ctx, botID, roomID, permissions.PermViewRoom); err != nil {
		return nil, err
	}
	embeds, err := NormalizeEmbeds(in.Embeds.List, nil)
	if err != nil {
		return nil, err
	}
	m := &Message{RoomID: roomID, ID: id.Next(), SenderID: botID, Plaintext: in.Plaintext}
	m.CreatedAt = time.Now().UTC()
	m.UpdatedAt = m.CreatedAt
	m.SetEmbeds(embeds)
	m.SetInteraction(in.Interaction)
	components, err := NormalizeComponents(in.Components.List)
	if err != nil {
		return nil, err
	}
	m.SetComponents(components)
	return m, nil
}

// UserObjects is the accounts as messages embed them, by id.
func (s *Service) UserObjects(ctx context.Context, ids []int64) map[int64]map[string]interface{} {
	return s.userObjects(ctx, ids)
}
