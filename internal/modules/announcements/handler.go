package announcements

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/webhooks"
)

// Handler serves the announcement routes.
type Handler struct {
	svc *Service
	// write renders a message the way the messages routes do.
	write func(c fiber.Ctx, m *messages.Message) error
}

// NewHandler builds the handler.
func NewHandler(svc *Service, write func(c fiber.Ctx, m *messages.Message) error) *Handler {
	return &Handler{svc: svc, write: write}
}

func (h *Handler) fail(c fiber.Ctx, err error, _ string) error {
	var rate *PublishRateError
	switch {
	case errors.As(err, &rate):
		secs := int(rate.RetryAfter.Round(time.Second) / time.Second)
		if secs < 1 {
			secs = 1
		}
		c.Set("Retry-After", strconv.Itoa(secs))
		return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{"error": err.Error(), "code": "publish_rate_limited", "retry_after": secs})
	case errors.Is(err, ErrNotAnnouncement):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "not_announcement"})
	case errors.Is(err, ErrAgeRestricted):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "age_restricted"})
	case errors.Is(err, ErrFollowSelf):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "follow_self"})
	case errors.Is(err, ErrNoAccess), errors.Is(err, messages.ErrRoomNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown room"})
	case errors.Is(err, messages.ErrMessageNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "message not found"})
	case errors.Is(err, messages.ErrNotPublishable):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "not_publishable"})
	case errors.Is(err, webhooks.ErrAlreadyFollowing):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error(), "code": "already_following"})
	case errors.Is(err, webhooks.ErrFollowRoom):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_follow_target"})
	}
	var oe *messages.OriginError
	if errors.As(err, &oe) {
		body := fiber.Map{"error": oe.Message}
		for k, v := range oe.Body {
			body[k] = v
		}
		return c.Status(oe.Status).JSON(body)
	}
	if errors.Is(err, messages.ErrOriginUnavailable) {
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": err.Error()})
	}
	if status, body, ok := messages.HTTPError(err); ok {
		return messages.WriteRefusal(c, status, body)
	}
	// A missing permission, a full room, a room the instance does not host: as the webhook
	// routes answer them (unknown errors are logged there and answered 500).
	return webhooks.Fail(c, err)
}

// followBody is POST /rooms/:id/followers: the room to follow into (Discord's
// webhook_channel_id is accepted too).
type followBody struct {
	WebhookRoomID    *messages.SnowflakeID `json:"webhook_room_id"`
	WebhookChannelID *messages.SnowflakeID `json:"webhook_channel_id"`
}

// Follow POST /rooms/:id/followers - follow this announcement room into one of your rooms.
func (h *Handler) Follow(c fiber.Ctx) error {
	user, _ := c.Locals(auth.LocalsKeyUser).(*auth.User)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	sourceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	var body followBody
	if err := c.Bind().Body(&body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid body"})
	}
	target := body.WebhookRoomID
	if target == nil {
		target = body.WebhookChannelID
	}
	if target == nil || *target == 0 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "webhook_room_id is required"})
	}
	f, err := h.svc.Follow(c.Context(), user, sourceID, int64(*target))
	if err != nil {
		return h.fail(c, err, "follow")
	}
	return c.JSON(fiber.Map{"room_id": id.Format(f.RoomID), "webhook_id": id.Format(f.WebhookID)})
}

// Publish POST /rooms/:id/messages/:message_id/crosspost - send a message to every follower.
func (h *Handler) Publish(c fiber.Ctx) error {
	user, _ := c.Locals(auth.LocalsKeyUser).(*auth.User)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	roomID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	msgID, err := id.Parse(c.Params("message_id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid message id"})
	}
	m, err := h.svc.Publish(c.Context(), user, roomID, msgID)
	if err != nil {
		return h.fail(c, err, "publish")
	}
	return h.write(c, m)
}
