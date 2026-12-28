package spaces

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/automod"
	"github.com/StrafeChat/equinox/internal/id"
)

// automodRuleJSON is a rule with its rooms as ids, those of them the reader can see.
func automodRuleJSON(r automod.Rule, rooms map[int64]string) automod.Rule {
	out := []string{}
	for rid, tag := range rooms {
		if slices.Contains(r.ExemptRooms, tag) {
			out = append(out, id.Format(rid))
		}
	}
	slices.Sort(out)
	r.ExemptRooms = out
	return r
}

// ListAutomodRules GET /spaces/:id/automod/rules.
func (h *Handler) ListAutomodRules(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	rules, err := h.svc.AutomodRules(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	rooms := map[int64]string{}
	if slices.ContainsFunc(rules, func(r automod.Rule) bool { return len(r.ExemptRooms) > 0 }) {
		if rooms, err = h.svc.VisibleRoomTags(c.Context(), user.ID, ids[0]); err != nil {
			return spaceError(c, err, map[string]any{"space_id": ids[0]})
		}
	}
	out := make([]automod.Rule, 0, len(rules))
	for _, r := range rules {
		out = append(out, automodRuleJSON(r, rooms))
	}
	return c.JSON(out)
}

// PutAutomodRule POST /spaces/:id/automod/rules and PUT /spaces/:id/automod/rules/:ruleId, the
// whole rule in the body either way.
func (h *Handler) PutAutomodRule(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	var rule automod.Rule
	if err := json.Unmarshal(c.Body(), &rule); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	rule.ID = c.Params("ruleId")
	rooms := map[int64]string{}
	if len(rule.ExemptRooms) > 0 {
		var err error
		if rooms, err = h.svc.VisibleRoomTags(c.Context(), user.ID, ids[0]); err != nil {
			return spaceError(c, err, map[string]any{"space_id": ids[0]})
		}
	}
	var tags []string
	for _, raw := range rule.ExemptRooms {
		if rid, err := id.Parse(raw); err == nil && rooms[rid] != "" {
			tags = append(tags, rooms[rid])
		}
	}
	rule.ExemptRooms = tags
	saved, err := h.svc.PutAutomodRule(c.Context(), user.ID, ids[0], rule)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	status := http.StatusOK
	if rule.ID == "" {
		status = http.StatusCreated
	}
	return c.Status(status).JSON(automodRuleJSON(*saved, rooms))
}

// DeleteAutomodRule DELETE /spaces/:id/automod/rules/:ruleId.
func (h *Handler) DeleteAutomodRule(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	if err := h.svc.DeleteAutomodRule(c.Context(), user.ID, ids[0], c.Params("ruleId")); err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.SendStatus(http.StatusNoContent)
}
