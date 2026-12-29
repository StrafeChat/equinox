package messages

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// What the scheduled module needs to write a message now and send it later. Sending is Create,
// at the time, with every check it makes.

// ErrEncryptionChanged: the room's end-to-end encryption was turned on or off after the message
// was written for it. It is not sent: its text would reach a server that was not meant to read
// it, or a room that expects it encrypted.
var ErrEncryptionChanged = errors.New("this room's encryption is not what the message was written for")

// CheckSend refuses what Create would refuse now, apart from the limits on when and what
// (slowmode, verification level, automod), and answers the uploads the message would carry.
func (s *Service) CheckSend(ctx context.Context, userID, roomID int64, encrypted bool, uploads []string) ([]Attachment, error) {
	need := []int64{permissions.PermSendMessages}
	if len(uploads) > 0 {
		need = append(need, permissions.PermAttachFiles)
	}
	room, participants, err := s.authorize(ctx, userID, roomID, need...)
	if err != nil {
		return nil, err
	}
	if encrypted == roomE2EEOff(room) {
		return nil, ErrEncryptionChanged
	}
	if err := s.checkPMRecipient(ctx, userID, room, participants); err != nil {
		return nil, err
	}
	return s.claimAttachments(ctx, userID, roomID, uploads, encrypted)
}

// checkPMRecipient refuses a message to someone who cannot be written to. A direct message
// across a block is refused here, not merely hidden by the client - otherwise the blocked side
// keeps delivering (and notifying) through the existing room.
func (s *Service) checkPMRecipient(ctx context.Context, userID int64, room *rooms.Room, participants []int64) error {
	if room.Type != rooms.TypePM || len(participants) != 2 {
		return nil
	}
	other := participants[0]
	if other == userID {
		other = participants[1]
	}
	if other == userID {
		return nil
	}
	// The other account was deleted (no row, or a tombstoned shadow): the PM stays
	// readable but nobody can write into it any more.
	ou, uerr := s.userRepo.GetByID(ctx, other)
	if uerr == nil && (ou == nil || ou.IsDeleted()) {
		return ErrRecipientDeleted
	}
	if auth.Suspended(ctx, ou) {
		return ErrRecipientSuspended
	}
	blocked, err := s.blockedBetween(ctx, userID, other)
	if err != nil {
		return err
	}
	if blocked {
		return ErrBlocked
	}
	// An official DM is one-way: the instance account never reads, so a reply would
	// be a dead letter. Refuse it unless the sender IS the official account.
	if uerr == nil && ou.System {
		return ErrSystemReadOnly
	}
	return nil
}

// ValidateContent refuses a body no message may have.
func ValidateContent(plaintext, ciphertext string) error {
	return validateContent(plaintext, ciphertext)
}

// HoldUploads keeps uploads no message has claimed from the orphan sweep until a day after
// `until`; a time now or past gives them up.
func (s *Service) HoldUploads(ctx context.Context, roomID int64, list []Attachment, until time.Time) {
	if s.redis == nil {
		return
	}
	for _, a := range list {
		aid, err := id.Parse(a.ID)
		if err != nil {
			continue
		}
		z := redis.Z{Score: float64(until.Unix()), Member: pendingMember(roomID, aid)}
		if err := s.redis.ZAdd(ctx, s.pendingUploadsKey(), z).Err(); err != nil {
			logger.Err("messages", err, map[string]any{"stage": "hold_upload", "room_id": roomID})
		}
	}
}

// RetryAfter is how long to wait before a send refused only for coming too soon (slowmode, or
// the hosting instance's rate limit) is worth another try; 0 for any other error.
func RetryAfter(err error) time.Duration {
	var slow *SlowmodeError
	if errors.As(err, &slow) {
		return max(slow.RetryAfter, time.Second)
	}
	var oe *OriginError
	if !errors.As(err, &oe) || oe.Status != http.StatusTooManyRequests {
		return 0
	}
	if secs, ok := oe.Body["retry_after"].(int); ok && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return time.Minute
}

// Refusal is the status and body that answer a send's error, whoever asks and whenever.
func Refusal(err error) (int, fiber.Map) {
	var oe *OriginError
	switch {
	case errors.As(err, &oe):
		body := fiber.Map{"error": oe.Message}
		for k, v := range oe.Body {
			body[k] = v
		}
		return oe.Status, body
	case errors.Is(err, ErrOriginUnavailable):
		return http.StatusBadGateway, fiber.Map{"error": err.Error()}
	case errors.Is(err, ErrRoomNotFound):
		return http.StatusNotFound, fiber.Map{"error": err.Error()}
	case errors.Is(err, ErrEncryptionChanged):
		return http.StatusConflict, fiber.Map{"error": err.Error(), "code": "encryption_changed"}
	}
	if status, body, ok := HTTPError(err); ok {
		return status, body
	}
	logger.Err("messages", err, map[string]any{"stage": "refusal"})
	return http.StatusInternalServerError, fiber.Map{"error": "internal error"}
}
