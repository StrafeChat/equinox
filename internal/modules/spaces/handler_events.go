package spaces

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/nebula"
)

func eventJSON(e *SpaceEvent) fiber.Map {
	m := fiber.Map(e.JSON(time.Now().UTC()))
	m["rsvp"] = e.Mine.JSON()
	return m
}

// managed answers a change of an event with it and the caller's own answer.
func (h *Handler) managed(c fiber.Ctx, e *SpaceEvent, userID int64) error {
	mine, err := h.svc.events.GetRSVP(c.Context(), e.SpaceID, e.ID, userID)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": e.SpaceID, "event_id": e.ID})
	}
	e.Mine = mine
	return c.JSON(eventJSON(e))
}

func eventsJSON(list []SpaceEvent) []fiber.Map {
	out := make([]fiber.Map, 0, len(list))
	for i := range list {
		out = append(out, eventJSON(&list[i]))
	}
	return out
}

// ListEvents GET /spaces/:id/events - what is coming up and what was in the last two weeks.
func (h *Handler) ListEvents(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	list, err := h.svc.SpaceEvents(c.Context(), user.ID, ids[0])
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.JSON(eventsJSON(list))
}

// MyEvents GET /users/@me/events - what the caller is going to or interested in.
func (h *Handler) MyEvents(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	list, err := h.svc.MyEvents(c.Context(), user.ID)
	if err != nil {
		return spaceError(c, err, map[string]any{"user_id": user.ID})
	}
	return c.JSON(eventsJSON(list))
}

// CreateEvent POST /spaces/:id/events. Body: EventInput.
func (h *Handler) CreateEvent(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id")
	if !ok {
		return nil
	}
	var in EventInput
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	e, err := h.svc.CreateEvent(c.Context(), user.ID, ids[0], &in)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0]})
	}
	return c.Status(http.StatusCreated).JSON(eventJSON(e))
}

// PatchEvent PATCH /spaces/:id/events/:eventId. Body: the EventInput fields to change.
func (h *Handler) PatchEvent(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "eventId")
	if !ok {
		return nil
	}
	var in EventInput
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	e, err := h.svc.UpdateEvent(c.Context(), user.ID, ids[0], ids[1], &in)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0], "event_id": ids[1]})
	}
	return h.managed(c, e, user.ID)
}

// DeleteEvent DELETE /spaces/:id/events/:eventId.
func (h *Handler) DeleteEvent(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "eventId")
	if !ok {
		return nil
	}
	if err := h.svc.DeleteEvent(c.Context(), user.ID, ids[0], ids[1]); err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0], "event_id": ids[1]})
	}
	return c.SendStatus(http.StatusNoContent)
}

// PutEventRSVP PUT /spaces/:id/events/:eventId/rsvp. Body: { "status": "going" | "interested"
// | "declined", "remind_minutes": 0 | 10 | 60 | 1440 | null }.
func (h *Handler) PutEventRSVP(c fiber.Ctx) error {
	var body struct {
		Status string `json:"status"`
		Remind *int   `json:"remind_minutes"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	if body.Status == "" {
		return spaceError(c, ErrInvalidRSVP, nil)
	}
	return h.answer(c, body.Status, body.Remind)
}

// DeleteEventRSVP DELETE /spaces/:id/events/:eventId/rsvp takes the answer back.
func (h *Handler) DeleteEventRSVP(c fiber.Ctx) error { return h.answer(c, "", nil) }

func (h *Handler) answer(c fiber.Ctx, status string, remind *int) error {
	user, ids, ok := noteParams(c, "id", "eventId")
	if !ok {
		return nil
	}
	e, err := h.svc.AnswerEvent(c.Context(), user, ids[0], ids[1], status, remind)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0], "event_id": ids[1]})
	}
	return c.JSON(eventJSON(e))
}

// EventPeople GET /spaces/:id/events/:eventId/people?status=going&after=<next>.
func (h *Handler) EventPeople(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "eventId")
	if !ok {
		return nil
	}
	people, next, err := h.svc.EventPeople(c.Context(), user.ID, ids[0], ids[1], c.Query("status"), c.Query("after"))
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0], "event_id": ids[1]})
	}
	out := make([]fiber.Map, 0, len(people))
	for _, u := range people {
		out = append(out, userSummary(u))
	}
	m := fiber.Map{"people": out, "next": nil}
	if next != "" {
		m["next"] = next
	}
	return c.JSON(m)
}

// PostEventCover POST /spaces/:id/events/:eventId/cover (multipart field "file"). On a mirror
// the picture stays on the mirror's Nebula and its address goes to the origin.
func (h *Handler) PostEventCover(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "eventId")
	if !ok {
		return nil
	}
	fields := map[string]any{"space_id": ids[0], "event_id": ids[1]}
	cfg := h.cfg
	if cfg == nil || strings.TrimSpace(cfg.Nebula.BaseURL) == "" || strings.TrimSpace(cfg.Nebula.UploadSecret) == "" {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "file uploads are not configured"})
	}
	// Permission first, upload second (same order as PostSpaceIcon).
	if err := h.svc.CanManageEvents(c.Context(), user.ID, ids[0]); err != nil {
		return spaceError(c, err, fields)
	}
	fh, err := c.FormFile("file")
	if err != nil || fh == nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing file field"})
	}
	if limit := max(cfg.Nebula.AvatarMaxBytes, cfg.Nebula.BannerMaxBytes); fh.Size <= 0 || fh.Size > int64(limit) {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid file size"})
	}
	ext := strings.ToLower(path.Ext(fh.Filename))
	mime := spaceIconMIME[ext]
	if mime == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "unsupported image type (use jpg, png, gif, or webp)"})
	}
	src, err := fh.Open()
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "could not read file"})
	}
	defer src.Close()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return spaceError(c, err, fields)
	}
	key := eventCoverPrefix(ids[0]) + "banner-" + hex.EncodeToString(suffix[:]) + ext
	if err := nebula.Put(c.Context(), cfg.Nebula.BaseURL, cfg.Nebula.UploadSecret, key, src, mime, fh.Size); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": ids[0], "key": key})
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "could not store image"})
	}
	url := nebula.PublicBase(cfg.Nebula.BaseURL, cfg.Nebula.PublicURL) + "/v1/" + key
	e, err := h.svc.SetEventCover(c.Context(), user.ID, ids[0], ids[1], url)
	if err != nil {
		if status, _, refused := HTTPError(err); refused && status < http.StatusInternalServerError {
			h.svc.releaseEventCover(c.Context(), ids[0], url, false)
		}
		return spaceError(c, err, fields)
	}
	return h.managed(c, e, user.ID)
}

// DeleteEventCover DELETE /spaces/:id/events/:eventId/cover.
func (h *Handler) DeleteEventCover(c fiber.Ctx) error {
	user, ids, ok := noteParams(c, "id", "eventId")
	if !ok {
		return nil
	}
	e, err := h.svc.SetEventCover(c.Context(), user.ID, ids[0], ids[1], "")
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": ids[0], "event_id": ids[1]})
	}
	return h.managed(c, e, user.ID)
}
