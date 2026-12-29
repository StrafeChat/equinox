package spaces

import "github.com/gofiber/fiber/v3"

// ListInstances GET /spaces/:id/instances: the space's members, counted by instance.
func (h *Handler) ListInstances(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	list, err := h.svc.SpaceInstances(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.JSON(list)
}

// RemoveOutsiders POST /spaces/:id/instances/remove-outsiders.
func (h *Handler) RemoveOutsiders(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	res, err := h.svc.RemoveOutsiders(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.JSON(res)
}
