package games

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Handler is the HTTP side of game details and recent activity.
type Handler struct {
	lookup  *Lookup
	history *History
	// requester is the signed peer of a federation request.
	requester func(c fiber.Ctx) string
}

// NewHandler wires the handler; requester comes from the federation engine (nil when off).
func NewHandler(lookup *Lookup, history *History, requester func(fiber.Ctx) string) *Handler {
	return &Handler{lookup: lookup, history: history, requester: requester}
}

func internalError(c fiber.Ctx, err error) error {
	if !errors.Is(err, context.Canceled) {
		logger.Err("games", err, map[string]any{"path": c.Route().Path})
	}
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// Lookup is POST /games/lookup {names: [...]}: {games: {name: details | null}}. null means
// IGDB has no such game; a name left out could not be answered this time.
func (h *Handler) Lookup(c fiber.Ctx) error {
	if !h.lookup.Enabled() {
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": ErrNotConfigured.Error(), "code": "game_details_off"})
	}
	var body struct {
		Names []string `json:"names"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if len(body.Names) == 0 || len(body.Names) > MaxLookupNames {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "names must hold 1 to 20 game names", "code": "invalid_names"})
	}
	ctx, cancel := context.WithTimeout(c.Context(), 10*time.Second)
	defer cancel()
	found, err := h.lookup.Find(ctx, body.Names)
	if err != nil {
		if errors.Is(err, ErrUpstream) || errors.Is(err, context.DeadlineExceeded) {
			return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": ErrUpstream.Error(), "code": "game_details_unavailable"})
		}
		return internalError(c, err)
	}
	return c.JSON(fiber.Map{"games": found})
}

// Mine is GET /users/@me/recent-activity: {enabled, games}.
func (h *Handler) Mine(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if u.Bot {
		return c.JSON(fiber.Map{"enabled": false, "games": []Entry{}})
	}
	on, list, err := h.history.Mine(c.Context(), u)
	if err != nil {
		return internalError(c, err)
	}
	return c.JSON(fiber.Map{"enabled": on, "games": list})
}

// Patch is PATCH /users/@me/recent-activity {enabled}. Turning it off deletes the list.
func (h *Handler) Patch(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if u.Bot || u.System {
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": "bots have no recent activity", "code": "bot_account"})
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil || body.Enabled == nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "enabled must be true or false"})
	}
	if err := h.history.SetEnabled(c.Context(), u, *body.Enabled); err != nil {
		return internalError(c, err)
	}
	on, list, err := h.history.Mine(c.Context(), u)
	if err != nil {
		return internalError(c, err)
	}
	return c.JSON(fiber.Map{"enabled": on, "games": list})
}

// Remove is DELETE /users/@me/recent-activity?name=: one game, or every game without a name.
func (h *Handler) Remove(c fiber.Ctx) error {
	u := auth.GetUser(c)
	if u == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	name := c.Query("name")
	if len(name) > 1024 {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "name too long"})
	}
	if err := h.history.Remove(c.Context(), u, name); err != nil {
		return internalError(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ForUser is GET /users/:id/recent-activity: {games}, empty when the caller may not see it.
func (h *Handler) ForUser(c fiber.Ctx) error {
	viewer := auth.GetUser(c)
	targetID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid user id"})
	}
	list, err := h.history.For(c.Context(), viewer, targetID)
	if err != nil {
		return internalError(c, err)
	}
	return c.JSON(fiber.Map{"games": list})
}

// Federated is POST /federation/v1/users/recent-activity, a peer asking for a viewer of its own.
func (h *Handler) Federated(c fiber.Ctx) error {
	var body FederatedRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil || body.User == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	requester := ""
	if h.requester != nil {
		requester = h.requester(c)
	}
	reply, err := h.history.ForPeer(c.Context(), requester, body)
	if err != nil {
		return internalError(c, err)
	}
	return c.JSON(reply)
}
