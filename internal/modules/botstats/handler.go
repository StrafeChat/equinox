package botstats

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/applications"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// Get GET /applications/:id/stats?days=30
func (h *Handler) Get(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	appID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid application id"})
	}
	days, _ := strconv.Atoi(c.Query("days", "30"))
	out, err := h.svc.Of(c.Context(), user.ID, appID, days)
	switch {
	case err == nil:
		c.Set("Cache-Control", "no-store")
		return c.JSON(out)
	case errors.Is(err, ErrDays):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, applications.ErrNotOwner):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, applications.ErrNotFound), errors.Is(err, applications.ErrNoBot):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": err.Error()})
	}
	logger.Err("botstats", err, map[string]any{"path": c.Path()})
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}
