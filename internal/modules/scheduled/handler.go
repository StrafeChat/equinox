package scheduled

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Handler serves /users/@me/scheduled-messages.
type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// person is the signed-in account, or nil after answering: a bot has a clock of its own.
func person(c fiber.Ctx) (*auth.User, error) {
	u := auth.GetUser(c)
	if u == nil {
		return nil, c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if u.Bot {
		return nil, c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "bots cannot schedule messages"})
	}
	return u, nil
}

// item is the signed-in account and the item in the path.
func item(c fiber.Ctx) (*auth.User, int64, error) {
	u, err := person(c)
	if u == nil {
		return nil, 0, err
	}
	itemID, err := id.Parse(c.Params("id"))
	if err != nil {
		return nil, 0, c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid id"})
	}
	return u, itemID, nil
}

func fail(c fiber.Ctx, err error) error {
	answer := func(status int, code string) error {
		return c.Status(status).JSON(fiber.Map{"error": err.Error(), "code": code})
	}
	switch {
	case errors.Is(err, ErrTime):
		return answer(http.StatusBadRequest, "invalid_send_at")
	case errors.Is(err, ErrEmpty):
		return answer(http.StatusBadRequest, "empty_message")
	case errors.Is(err, ErrNeedsDevice):
		return answer(http.StatusBadRequest, "ciphertext_required")
	case errors.Is(err, ErrNotFound):
		return answer(http.StatusNotFound, "unknown_scheduled_message")
	case errors.Is(err, ErrFull):
		return answer(http.StatusConflict, "scheduled_messages_full")
	case errors.Is(err, ErrBusy):
		return answer(http.StatusConflict, "scheduled_message_busy")
	}
	status, body := Refusal(err)
	return messages.WriteRefusal(c, status, body)
}

func badBody(c fiber.Ctx) error {
	return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON (send_at is an RFC 3339 time)"})
}

// List is GET: {"items": [...]}, soonest first.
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
	for i := range items {
		out[i] = h.svc.JSON(&items[i])
	}
	return c.JSON(fiber.Map{"items": out})
}

// Create is POST {"room_id", "send_at", "plaintext" | "ciphertext", ...}.
func (h *Handler) Create(c fiber.Ctx) error {
	u, err := person(c)
	if u == nil {
		return err
	}
	var in struct {
		RoomID       messages.SnowflakeID  `json:"room_id"`
		SendAt       time.Time             `json:"send_at"`
		Plaintext    string                `json:"plaintext"`
		Ciphertext   string                `json:"ciphertext"`
		ReplyToID    *messages.SnowflakeID `json:"reply_to_id"`
		ReplyMention bool                  `json:"reply_mention"`
		Attachments  []string              `json:"attachments"`
	}
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return badBody(c)
	}
	it, err := h.svc.Create(c.Context(), u.ID, Draft{
		RoomID: int64(in.RoomID), SendAt: in.SendAt, Plaintext: in.Plaintext, Ciphertext: in.Ciphertext,
		ReplyToID: in.ReplyToID.Int64Ptr(), ReplyMention: in.ReplyMention, Attachments: in.Attachments,
	})
	if err != nil {
		return fail(c, err)
	}
	return c.Status(http.StatusCreated).JSON(h.svc.JSON(it))
}

// Edit is PATCH /:id {"content"?, "send_at"?}.
func (h *Handler) Edit(c fiber.Ctx) error {
	u, itemID, err := item(c)
	if u == nil {
		return err
	}
	var in struct {
		Content *string    `json:"content"`
		SendAt  *time.Time `json:"send_at"`
	}
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return badBody(c)
	}
	it, err := h.svc.Edit(c.Context(), u.ID, itemID, in.Content, in.SendAt)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSON(it))
}

// Cancel is DELETE /:id.
func (h *Handler) Cancel(c fiber.Ctx) error {
	u, itemID, err := item(c)
	if u == nil {
		return err
	}
	if err := h.svc.Cancel(c.Context(), u.ID, itemID); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// Send is POST /:id/send. The body, for an encrypted room only, is the message as
// POST /rooms/:id/messages takes it.
func (h *Handler) Send(c fiber.Ctx) error {
	u, itemID, err := item(c)
	if u == nil {
		return err
	}
	var in messages.CreateMessageInput
	if raw := c.Body(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return badBody(c)
		}
	}
	if err := h.svc.Send(c.Context(), u.ID, itemID, &in); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}
