package messages

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/permissions"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
)

// What a message said before it was edited. A space chooses to keep it (spaces.edit_history, off
// unless it does), and its author and the room's moderators can read it. Only text is kept, only on
// the space's origin, and never from an end-to-end encrypted room, where there is none to keep.
const (
	EditHistoryDays = 30
	// maxVersions caps what a bot that edits all day leaves behind. The first version is never the
	// one that makes room, or a string of edits would push out what was said.
	maxVersions = 20
)

// ErrNoEditHistory: the space does not keep earlier versions, or the room is encrypted.
var ErrNoEditHistory = errors.New("earlier versions of messages are not kept in this room")

// Version is one text a message had before its current one.
type Version struct {
	MessageID int64
	WrittenAt time.Time
	Plaintext string
}

func (r *repo) SaveVersion(ctx context.Context, m *Message) error {
	seen, err := r.Versions(ctx, m.RoomID, m.ID)
	if err != nil {
		return err
	}
	if len(seen) >= maxVersions && !seen[len(seen)-1].WrittenAt.Equal(m.UpdatedAt) {
		if err := r.session.Session.Query("DELETE FROM message_edits WHERE room_id = ? AND message_id = ? AND written_at = ?",
			m.RoomID, m.ID, seen[1].WrittenAt).WithContext(ctx).Exec(); err != nil {
			return err
		}
	}
	return r.session.Session.Query("INSERT INTO message_edits (room_id, message_id, written_at, sender_id, plaintext) VALUES (?, ?, ?, ?, ?) USING TTL ?",
		m.RoomID, m.ID, m.UpdatedAt, m.SenderID, m.Plaintext, EditHistoryDays*24*60*60).WithContext(ctx).Exec()
}

// Versions are a message's kept versions, oldest first.
func (r *repo) Versions(ctx context.Context, roomID, msgID int64) ([]Version, error) {
	return readVersions(ctx, r.session, "SELECT message_id, written_at, plaintext FROM message_edits WHERE room_id = ? AND message_id = ?", roomID, msgID)
}

func (r *repo) DropVersions(ctx context.Context, roomID, msgID int64) error {
	return r.session.Session.Query("DELETE FROM message_edits WHERE room_id = ? AND message_id = ?", roomID, msgID).WithContext(ctx).Exec()
}

// Versions are every kept version of what one person wrote in a room, by message.
func (r *AuthoredReader) Versions(ctx context.Context, roomID, senderID int64) (map[int64][]Version, error) {
	list, err := readVersions(ctx, r.session, "SELECT message_id, written_at, plaintext FROM message_edits WHERE room_id = ? AND sender_id = ? ALLOW FILTERING", roomID, senderID)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	out := map[int64][]Version{}
	for _, v := range list {
		out[v.MessageID] = append(out[v.MessageID], v)
	}
	return out, nil
}

func readVersions(ctx context.Context, session gocqlx.Session, stmt string, args ...any) ([]Version, error) {
	iter := session.Session.Query(stmt, args...).WithContext(ctx).Iter()
	var out []Version
	var v Version
	for iter.Scan(&v.MessageID, &v.WrittenAt, &v.Plaintext) {
		out = append(out, v)
		v = Version{}
	}
	return out, iter.Close()
}

// keepVersion saves what m says before text replaces it. It runs before the edit is written, and the
// edit fails with it: a version kept for an edit that then loses a race is the current text, which
// EditHistory leaves out, while an edit without its version would be one nobody can look up.
func (s *Service) keepVersion(ctx context.Context, room *rooms.Room, m *Message, text string) error {
	if text == m.Plaintext || room.SpaceID == nil || !roomE2EEOff(room) || s.spaceAuth == nil {
		return nil
	}
	keeps, err := s.spaceAuth.KeepsEdits(ctx, *room.SpaceID)
	if err != nil || !keeps {
		return err
	}
	return s.repo.SaveVersion(ctx, m)
}

// dropVersions forgets what a message said before: a deleted message leaves nothing behind.
func (s *Service) dropVersions(ctx context.Context, room *rooms.Room, m *Message) {
	if m.UpdatedAt.After(m.CreatedAt) {
		s.forgetVersions(ctx, room, m.ID)
	}
}

func (s *Service) forgetVersions(ctx context.Context, room *rooms.Room, msgID int64) {
	if room.SpaceID == nil {
		return
	}
	if err := s.repo.DropVersions(ctx, room.ID, msgID); err != nil {
		logger.Err("messages", err, map[string]any{"stage": "drop_versions", "room_id": room.ID, "message_id": msgID})
	}
}

// EditHistory is what a message said before, newest first: for its author, and for whoever may
// manage messages in the room.
func (s *Service) EditHistory(ctx context.Context, userID, roomID, msgID int64) ([]Version, error) {
	room, _, err := s.authorize(ctx, userID, roomID, permissions.PermViewRoom, permissions.PermReadMessageHistory)
	if err != nil {
		return nil, err
	}
	if room.SpaceID == nil || !roomE2EEOff(room) {
		return nil, ErrNoEditHistory
	}
	if origin := s.remoteOrigin(ctx, room); origin != "" {
		return s.federator.EditHistoryRemote(ctx, origin, room, userID, msgID)
	}
	if keeps, err := s.spaceAuth.KeepsEdits(ctx, *room.SpaceID); err != nil {
		return nil, err
	} else if !keeps {
		return nil, ErrNoEditHistory
	}
	m, err := s.repo.GetByID(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	if m == nil || (m.DeletedAt != nil && !m.DeletedAt.IsZero()) {
		return nil, ErrMessageNotFound
	}
	if m.SenderID != userID || m.WebhookID != nil {
		perms, err := s.spaceAuth.EffectiveChannelPermissions(ctx, userID, *room.SpaceID, roomID)
		if err != nil {
			return nil, err
		}
		if !permissions.Has(perms, permissions.PermManageMessages) && !permissions.Has(perms, permissions.PermAdministrator) {
			return nil, ErrForbidden
		}
	}
	kept, err := s.repo.Versions(ctx, roomID, msgID)
	if err != nil {
		return nil, err
	}
	out := make([]Version, 0, len(kept))
	for i := len(kept) - 1; i >= 0; i-- {
		if kept[i].WrittenAt.Before(m.UpdatedAt) {
			out = append(out, kept[i])
		}
	}
	return out, nil
}

// EditHistory handles GET /rooms/:id/messages/:msg_id/edits.
func (h *Handler) EditHistory(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	roomID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	msgID, err := id.Parse(c.Params("msg_id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid message id"})
	}
	list, err := h.svc.EditHistory(c.Context(), user.ID, roomID, msgID)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "only the author and people who manage messages here can see earlier versions"})
		}
		return ReadError(c, err)
	}
	items := make([]fiber.Map, 0, len(list))
	for _, v := range list {
		items = append(items, fiber.Map{"content": v.Plaintext, "written_at": v.WrittenAt.UTC()})
	}
	return c.JSON(fiber.Map{"items": items, "kept_days": EditHistoryDays})
}
