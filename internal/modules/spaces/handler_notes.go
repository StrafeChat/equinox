package spaces

import (
	"encoding/json"
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// noteParams reads the caller and the named id parameters; ok false means it has answered.
func noteParams(c fiber.Ctx, names ...string) (actor *auth.User, ids []int64, ok bool) {
	actor = auth.GetUser(c)
	if actor == nil {
		_ = c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
		return nil, nil, false
	}
	for _, name := range names {
		v, err := id.Parse(c.Params(name))
		if err != nil {
			_ = c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid id"})
			return nil, nil, false
		}
		ids = append(ids, v)
	}
	return actor, ids, true
}

func noteJSON(n *MemberNote, author *auth.User) fiber.Map {
	m := fiber.Map{
		"id": id.Format(n.ID), "text": n.Text, "author_id": id.Format(n.AuthorID), "created_at": n.CreatedAt, "deletable": n.Deletable,
	}
	if author != nil {
		m["author"] = userSummary(author)
	}
	return m
}

// ListMemberNotes GET /spaces/:id/members/:userId/notes
func (h *Handler) ListMemberNotes(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "userId")
	if !ok {
		return nil
	}
	notes, authors, err := h.svc.ListMemberNotes(c.Context(), user.ID, ids[0], ids[1])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	out := make([]fiber.Map, 0, len(notes))
	for i := range notes {
		out = append(out, noteJSON(&notes[i], authors[notes[i].AuthorID]))
	}
	return c.JSON(out)
}

// AddMemberNote POST /spaces/:id/members/:userId/notes. Body: { "text": "..." }.
func (h *Handler) AddMemberNote(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "userId")
	if !ok {
		return nil
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	n, err := h.svc.AddMemberNote(c.Context(), user.ID, ids[0], ids[1], body.Text)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.Status(http.StatusCreated).JSON(noteJSON(n, user))
}

// DeleteMemberNote DELETE /spaces/:id/members/:userId/notes/:noteId
func (h *Handler) DeleteMemberNote(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "userId", "noteId")
	if !ok {
		return nil
	}
	if err := h.svc.DeleteMemberNote(c.Context(), user.ID, ids[0], ids[1], ids[2]); err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.SendStatus(http.StatusNoContent)
}

// MemberNoteCounts GET /spaces/:id/notes - {user id: number of notes}.
func (h *Handler) MemberNoteCounts(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	counts, err := h.svc.MemberNoteCounts(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	out := make(map[string]int, len(counts))
	for uid, n := range counts {
		out[id.Format(uid)] = n
	}
	return c.JSON(out)
}
