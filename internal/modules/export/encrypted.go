package export

import (
	"context"
	"time"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// The encrypted half of an export is made on the person's own device: it asks which rooms
// there are, fetches the ciphertexts of its own messages in them, and decrypts those with its
// own keys. Nothing here is new to a signed-in device - it could page through every room for
// the same - so no password is asked. The server never sees the result.

const (
	encryptedPage = 100
	// MaxEncryptedRooms is how many rooms one page may look through.
	MaxEncryptedRooms = 50
)

// Rooms is where the person may have written.
func (s *Service) Rooms(ctx context.Context, u *auth.User) ([]*Place, error) { return s.places(ctx, u) }

// Next is where the following page starts: the room it stopped in and the last message it has.
type Next struct {
	RoomID   string `json:"room_id"`
	BeforeID string `json:"before"`
}

// Sealed is one encrypted message, with what decrypting it takes. It names a message it replies
// to but does not carry it, unlike the room's own history: the room may be one the person can
// no longer read.
type Sealed struct {
	ID             string     `json:"id"`
	RoomID         string     `json:"room_id"`
	SenderID       string     `json:"sender_id"`
	SenderDeviceID string     `json:"sender_device_id"`
	Ciphertext     string     `json:"ciphertext"`
	ReplyToID      string     `json:"reply_to_id,omitempty"`
	CreatedAt      *time.Time `json:"created_at"`
	UpdatedAt      *time.Time `json:"updated_at"`
}

// Encrypted is the person's own encrypted messages in roomIDs, one room after the other, each
// newest first. before applies to the first room. next is nil once all of them are done.
func (s *Service) Encrypted(ctx context.Context, userID int64, roomIDs []int64, before int64) (page []Sealed, next *Next, err error) {
	page = []Sealed{}
	for _, roomID := range roomIDs {
		err := s.src.Messages.Each(ctx, roomID, userID, before, func(m *messages.Message) bool {
			if _, sealed := textOf(m); !sealed {
				return true
			}
			if len(page) == encryptedPage {
				last := page[len(page)-1]
				next = &Next{RoomID: id.Format(roomID), BeforeID: last.ID}
				if last.RoomID != id.Format(roomID) {
					// This room has not given anything yet: start it from its newest.
					next.BeforeID = "0"
				}
				return false
			}
			row := Sealed{ID: id.Format(m.ID), RoomID: id.Format(roomID), SenderID: id.Format(userID), SenderDeviceID: id.Format(m.SenderDeviceID),
				Ciphertext: m.Ciphertext, CreatedAt: when(m.CreatedAt), UpdatedAt: when(m.UpdatedAt)}
			if m.ReplyToID != nil {
				row.ReplyToID = id.Format(*m.ReplyToID)
			}
			page = append(page, row)
			return true
		})
		if err != nil {
			return nil, nil, err
		}
		if next != nil {
			return page, next, nil
		}
		before = 0
	}
	return page, nil, nil
}
