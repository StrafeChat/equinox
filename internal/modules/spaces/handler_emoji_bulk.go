package spaces

import (
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
)

// MaxEmojiBulkFiles caps the images one bulk request may carry. Ten 512 KB images stay far
// below the derived body limit, and with the route's own budget (routes/spaces.go) a
// manager can fill an empty space's 50 slots within a minute.
const MaxEmojiBulkFiles = 10

// PostEmojisBulk POST /spaces/:id/emojis/bulk (multipart: up to MaxEmojiBulkFiles "file"
// parts and as many "name" parts, paired in order). Every image goes through exactly what
// PostEmoji does - the same checks, Nebula upload, event, federation and one audit entry per
// emoji - and one refusal never stops the rest: the answer is 200 with a result per item, in
// request order. Only a refusal of the whole request (permission, malformed form) is an
// error status. Items past the space's free slots, and names already taken (in the space or
// earlier in the batch), are refused before anything is uploaded.
func (h *Handler) PostEmojisBulk(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	if !h.uploadsConfigured() {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "file uploads are not configured"})
	}
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	if err := h.svc.CanManageEmojis(c.Context(), user.ID, spaceID); err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	form, err := c.MultipartForm()
	if err != nil || form == nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "expected a multipart form"})
	}
	files := form.File["file"]
	names := form.Value["name"]
	switch {
	case len(files) == 0:
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing file field"})
	case len(files) > MaxEmojiBulkFiles:
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "at most " + itoa(MaxEmojiBulkFiles) + " images per request"})
	case len(names) != len(files):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "every file needs a name, in the same order"})
	}

	existing, err := h.svc.ListEmojis(c.Context(), user.ID, spaceID)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	free := MaxEmojisPerSpace - len(existing)
	taken := make(map[string]bool, len(existing)+len(files))
	for _, e := range existing {
		taken[strings.ToLower(e.Name)] = true
	}

	results := make([]fiber.Map, 0, len(files))
	created := 0
	fail := func(i int, name string, status int, msg string) {
		results = append(results, fiber.Map{"index": i, "name": name, "status": status, "error": msg})
	}
	for i, fh := range files {
		name, err := ValidateEmojiName(names[i])
		if err != nil {
			status, msg, _ := HTTPError(err)
			fail(i, names[i], status, msg)
			continue
		}
		if taken[strings.ToLower(name)] {
			fail(i, name, http.StatusBadRequest, ErrEmojiNameTaken.Error())
			continue
		}
		if created >= free {
			fail(i, name, http.StatusBadRequest, ErrEmojiLimit.Error())
			continue
		}
		e, err := h.createEmojiFromUpload(c.Context(), user.ID, spaceID, name, fh)
		if err != nil {
			status, msg := h.emojiUploadError(err, spaceID)
			fail(i, name, status, msg)
			continue
		}
		taken[strings.ToLower(e.Name)] = true
		created++
		results = append(results, fiber.Map{"index": i, "name": e.Name, "status": http.StatusCreated, "emoji": spaceEmojiToJSON(e)})
	}
	return c.JSON(fiber.Map{"created": created, "results": results})
}
