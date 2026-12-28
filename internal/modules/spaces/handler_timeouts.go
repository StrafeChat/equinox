package spaces

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// Seconds reads a duration a client gave in seconds. Anything out of range stays out of range,
// for the service to refuse.
func Seconds(n int64) time.Duration {
	if n < 0 || n > int64(MaxBan/time.Second)+1 {
		return -1
	}
	return time.Duration(n) * time.Second
}

func timeoutJSON(t *Timeout, users map[int64]*auth.User) fiber.Map {
	m := fiber.Map{"user_id": id.Format(t.UserID), "until": t.Until, "reason": t.Reason, "created_at": t.CreatedAt}
	if u := users[t.UserID]; u != nil {
		m["user"] = userSummary(u)
	}
	if t.ByID != 0 {
		m["by"] = id.Format(t.ByID)
		if u := users[t.ByID]; u != nil {
			m["by_user"] = userSummary(u)
		}
	}
	return m
}

// TimeOutMember PUT /spaces/:id/members/:userId/timeout. Body: { "duration": seconds, "reason" }.
func (h *Handler) TimeOutMember(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "userId")
	if !ok {
		return nil
	}
	var body struct {
		Duration int64  `json:"duration"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	t, err := h.svc.TimeOutMember(c.Context(), user.ID, ids[0], ids[1], Seconds(body.Duration), body.Reason)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.JSON(timeoutJSON(t, map[int64]*auth.User{user.ID: user}))
}

// EndTimeout DELETE /spaces/:id/members/:userId/timeout.
func (h *Handler) EndTimeout(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "userId")
	if !ok {
		return nil
	}
	if err := h.svc.EndTimeout(c.Context(), user.ID, ids[0], ids[1]); err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.SendStatus(http.StatusNoContent)
}

// ListTimeouts GET /spaces/:id/timeouts.
func (h *Handler) ListTimeouts(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	list, users, err := h.svc.ListTimeouts(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	out := make([]fiber.Map, 0, len(list))
	for i := range list {
		out = append(out, timeoutJSON(&list[i], users))
	}
	return c.JSON(out)
}
