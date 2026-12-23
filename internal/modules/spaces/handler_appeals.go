package spaces

import (
	"encoding/json"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// OwnBan GET /spaces/:id/bans/@me - whether the caller is banned, and what became of their
// appeal. :id may be id@domain, for a space this instance may no longer mirror.
func (h *Handler) OwnBan(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	ban, err := h.svc.OwnBanByRef(c.Context(), user.ID, c.Params("id"))
	if err != nil {
		return spaceError(c, err, map[string]any{"space_ref": c.Params("id")})
	}
	return c.JSON(ban)
}

// AppealBan POST /spaces/:id/bans/@me/appeal. Body: { "text": "..." }.
func (h *Handler) AppealBan(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	ban, err := h.svc.AppealBanByRef(c.Context(), user.ID, c.Params("id"), body.Text)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_ref": c.Params("id")})
	}
	return c.Status(http.StatusCreated).JSON(ban)
}

// DenyBanAppeal POST /spaces/:id/bans/:userId/appeal/deny
func (h *Handler) DenyBanAppeal(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	targetUserID, err := id.Parse(c.Params("userId"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid user id"})
	}
	if err := h.svc.DenyBanAppeal(c.Context(), user.ID, spaceID, targetUserID); err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	return c.SendStatus(http.StatusNoContent)
}
