package saved

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Handler serves /users/@me/saved-messages. Refused maps an error of Messages.CheckReadable
// to its answer (the messages module owns those errors).
type Handler struct {
	svc     *Service
	refused func(c fiber.Ctx, err error) error
}

func NewHandler(svc *Service, refused func(c fiber.Ctx, err error) error) *Handler {
	return &Handler{svc: svc, refused: refused}
}

// person is the signed-in account, or nil after answering: a bot has no list.
func person(c fiber.Ctx) (*auth.User, error) {
	u := auth.GetUser(c)
	if u == nil {
		return nil, c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if u.Bot {
		return nil, c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "bots cannot save messages"})
	}
	return u, nil
}

func fail(c fiber.Ctx, err error) error {
	logger.Err("saved", err, map[string]any{"path": c.Route().Path})
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// List is GET: {"items": [...]}, newest first, without the messages themselves.
func (h *Handler) List(c fiber.Ctx) error {
	u, err := person(c)
	if u == nil {
		return err
	}
	items, err := h.svc.List(c.Context(), u.ID)
	if err != nil {
		return fail(c, err)
	}
	out := make([]map[string]any, len(items))
	now := h.svc.now()
	for i := range items {
		out[i] = items[i].JSON(now)
	}
	return c.JSON(fiber.Map{"items": out})
}

// Put is PUT /:room_id/:message_id {"remind_at"?: time | null}. Left out, an existing
// reminder stays as it is.
func (h *Handler) Put(c fiber.Ctx) error {
	u, err := person(c)
	if u == nil {
		return err
	}
	roomID, err1 := id.Parse(c.Params("room_id"))
	msgID, err2 := id.Parse(c.Params("message_id"))
	if err1 != nil || err2 != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid id"})
	}
	var body struct {
		RemindAt json.RawMessage `json:"remind_at"`
	}
	if raw := c.Body(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
		}
	}
	var remindAt *time.Time
	if len(body.RemindAt) > 0 {
		if err := json.Unmarshal(body.RemindAt, &remindAt); err != nil {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "remind_at must be an RFC 3339 time or null"})
		}
	}
	it, err := h.svc.Save(c.Context(), u.ID, roomID, msgID, len(body.RemindAt) > 0, remindAt)
	switch {
	case errors.Is(err, ErrRemindTime):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_remind_at"})
	case errors.Is(err, ErrFull):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error(), "code": "saved_messages_full"})
	case err != nil:
		return h.refused(c, err)
	}
	return c.JSON(it.JSON(h.svc.now()))
}

// Delete is DELETE /:message_id.
func (h *Handler) Delete(c fiber.Ctx) error {
	u, err := person(c)
	if u == nil {
		return err
	}
	msgID, err := id.Parse(c.Params("message_id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid message id"})
	}
	if err := h.svc.Remove(c.Context(), u.ID, msgID); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}
