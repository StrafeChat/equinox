package commands

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/rooms"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

type Handler struct{ svc *Service }

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// Refusal is the status and body that answer an error of this module or of what it calls.
func Refusal(err error) (int, fiber.Map) {
	var ce *Error
	if errors.As(err, &ce) {
		body := fiber.Map{"error": ce.Message, "code": ce.Code}
		if ce.Path != "" {
			body["path"] = ce.Path
		}
		return ce.Status, body
	}
	if status, msg, ok := spaces.HTTPError(err); ok {
		return status, fiber.Map{"error": msg}
	}
	return messages.Refusal(err)
}

func fail(c fiber.Ctx, err error) error {
	status, body := Refusal(err)
	return messages.WriteRefusal(c, status, body)
}

func badJSON(c fiber.Ctx) error {
	return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
}

// params is the caller and the ids in the path; ok is false once it has answered.
func params(c fiber.Ctx, names ...string) (user *auth.User, ids []int64, ok bool) {
	if user = auth.GetUser(c); user == nil {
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
	return user, ids, true
}

func wires(list []Command) []Wire {
	out := make([]Wire, len(list))
	for i := range list {
		out[i] = list[i].Wire()
	}
	return out
}

// List GET /applications/:id/commands.
func (h *Handler) List(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	list, err := h.svc.Commands(c.Context(), user, ids[0])
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(wires(list))
}

// Put PUT /applications/:id/commands - the whole list.
func (h *Handler) Put(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	var in []Input
	if json.Unmarshal(c.Body(), &in) != nil {
		return badJSON(c)
	}
	list, err := h.svc.Declare(c.Context(), user, ids[0], in, true)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(wires(list))
}

// Post POST /applications/:id/commands - add one, or replace the one with its type and name.
func (h *Handler) Post(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	var in Input
	if json.Unmarshal(c.Body(), &in) != nil {
		return badJSON(c)
	}
	list, err := h.svc.Declare(c.Context(), user, ids[0], []Input{in}, false)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(list[0].Wire())
}

// Delete DELETE /applications/:id/commands/:commandId.
func (h *Handler) Delete(c fiber.Ctx) error {
	user, ids, ok := params(c, "id", "commandId")
	if !ok {
		return nil
	}
	if err := h.svc.Remove(c.Context(), user, ids[0], ids[1]); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// Usable GET /rooms/:id/commands - what the caller may use in the room, by bot.
func (h *Handler) Usable(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	found, err := h.svc.Usable(c.Context(), user, ids[0])
	if err != nil {
		return fail(c, err)
	}
	botIDs := make([]int64, len(found))
	for i := range found {
		botIDs[i] = found[i].Bot.ID
	}
	users := h.svc.msgs.UserObjects(c.Context(), botIDs)
	out := make([]fiber.Map, len(found))
	for i, b := range found {
		out[i] = fiber.Map{"bot": users[b.Bot.ID], "commands": wires(b.Commands)}
	}
	return c.JSON(fiber.Map{"bots": out})
}

// Invoke POST /rooms/:id/interactions.
func (h *Handler) Invoke(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	var in Request
	if json.Unmarshal(c.Body(), &in) != nil {
		return badJSON(c)
	}
	iid, err := h.svc.Invoke(c.Context(), user, ids[0], &in)
	if err != nil {
		return fail(c, err)
	}
	return c.Status(http.StatusAccepted).JSON(fiber.Map{"id": id.Format(iid)})
}

func answered(c fiber.Ctx, m map[string]any, err error) error {
	switch {
	case err != nil:
		return fail(c, err)
	case m == nil:
		return c.SendStatus(http.StatusNoContent)
	}
	return c.JSON(m)
}

// Callback POST /interactions/:id/callback - a bot's first answer.
func (h *Handler) Callback(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	var in Callback
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return messages.BadBody(c, err)
	}
	m, err := h.svc.Respond(c.Context(), user, ids[0], &in)
	return answered(c, m, err)
}

// FollowUp POST /interactions/:id/messages.
func (h *Handler) FollowUp(c fiber.Ctx) error { return h.message(c, h.svc.FollowUp) }

// EditOriginal PATCH /interactions/:id/messages/@original.
func (h *Handler) EditOriginal(c fiber.Ctx) error { return h.message(c, h.svc.EditOriginal) }

func (h *Handler) message(c fiber.Ctx, do messageCall) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	var in AnswerData
	if err := json.Unmarshal(c.Body(), &in); err != nil {
		return messages.BadBody(c, err)
	}
	m, err := do(c.Context(), user, ids[0], &in)
	return answered(c, m, err)
}

// DeleteOriginal DELETE /interactions/:id/messages/@original.
func (h *Handler) DeleteOriginal(c fiber.Ctx) error {
	user, ids, ok := params(c, "id")
	if !ok {
		return nil
	}
	return answered(c, nil, h.svc.DeleteOriginal(c.Context(), user, ids[0]))
}

// ruleBody is a CommandRule as clients read and write it: rooms by the ids they have here.
type ruleBody struct {
	Enabled  *bool    `json:"enabled"`
	RoleIDs  []string `json:"role_ids"`
	RoomMode string   `json:"room_mode"`
	RoomIDs  []string `json:"room_ids"`
}

type settingsBody struct {
	ruleBody
	Commands map[string]ruleBody `json:"commands"`
}

// Settings GET /spaces/:id/bots/:botId/commands - the bot's commands and who may use them.
func (h *Handler) Settings(c fiber.Ctx) error {
	user, ids, ok := params(c, "id", "botId")
	if !ok {
		return nil
	}
	list, set, err := h.svc.Managed(c.Context(), user, ids[0], ids[1])
	if err != nil {
		return fail(c, err)
	}
	byTag, err := h.svc.roomsByTag(c, user.ID, ids[0])
	if err != nil {
		return fail(c, err)
	}
	show := func(r spaces.CommandRule) ruleBody {
		on := !r.Disabled
		b := ruleBody{Enabled: &on, RoleIDs: append([]string{}, r.Roles...), RoomMode: r.RoomMode, RoomIDs: []string{}}
		for _, tag := range r.Rooms {
			if rid := byTag[tag]; rid != "" { // else a room they cannot see
				b.RoomIDs = append(b.RoomIDs, rid)
			}
		}
		return b
	}
	body := settingsBody{ruleBody: show(set.All), Commands: map[string]ruleBody{}}
	for key, r := range set.Commands {
		body.Commands[key] = show(r)
	}
	return c.JSON(fiber.Map{"commands": wires(list), "settings": body})
}

// PutSettings PUT /spaces/:id/bots/:botId/commands - all of the bot's settings.
func (h *Handler) PutSettings(c fiber.Ctx) error {
	user, ids, ok := params(c, "id", "botId")
	if !ok {
		return nil
	}
	var in settingsBody
	if json.Unmarshal(c.Body(), &in) != nil {
		return badJSON(c)
	}
	byTag, err := h.svc.roomsByTag(c, user.ID, ids[0])
	if err != nil {
		return fail(c, err)
	}
	byRoom := make(map[string]string, len(byTag))
	for tag, rid := range byTag {
		byRoom[rid] = tag
	}
	read := func(b ruleBody) spaces.CommandRule {
		r := spaces.CommandRule{Disabled: b.Enabled != nil && !*b.Enabled, Roles: slices.Clone(b.RoleIDs), RoomMode: b.RoomMode}
		for _, rid := range b.RoomIDs {
			if tag := byRoom[rid]; tag != "" {
				r.Rooms = append(r.Rooms, tag)
			}
		}
		return r
	}
	set := &spaces.CommandSettings{BotID: ids[1], All: read(in.ruleBody), Commands: map[string]spaces.CommandRule{}}
	for key, b := range in.Commands {
		set.Commands[key] = read(b)
	}
	if err := h.svc.SetSettings(c.Context(), user.ID, ids[0], set); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

func (s *Service) roomsByTag(c fiber.Ctx, userID, spaceID int64) (map[string]string, error) {
	list, _, err := s.space.VisibleSpaceRooms(c.Context(), userID, spaceID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(list))
	for _, r := range list {
		if r.Type == rooms.TypeSpaceText || r.Type == rooms.TypeSpaceVoice || r.Type == rooms.TypeForum {
			ids = append(ids, r.ID)
		}
	}
	out := make(map[string]string, len(ids))
	for rid, tag := range s.space.RoomTags(c.Context(), spaceID, ids) {
		out[tag] = id.Format(rid)
	}
	return out, nil
}
