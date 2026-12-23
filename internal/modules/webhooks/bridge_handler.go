package webhooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
	"github.com/StrafeChat/equinox/internal/modules/spaces"
)

// The bridges' HTTP surface (routes/webhooks.go mounts it). Every route takes RequireAuth: a
// person's session for management, moderation and consent; the driving bot's `Authorization:
// Bot` token for driving.

// bridgeFail answers a bridge error with a status and a stable code, falling back to the
// webhooks' own mapping.
func bridgeFail(c fiber.Ctx, err error) error {
	var ie *InactiveError
	var pr *PrivateRoomError
	var bl *BridgeLimitError
	var slow *messages.SlowmodeError
	code := func(status int, code string, extra ...interface{}) error {
		body := fiber.Map{"error": err.Error(), "code": code}
		for i := 0; i+1 < len(extra); i += 2 {
			body[extra[i].(string)] = extra[i+1]
		}
		return c.Status(status).JSON(body)
	}
	switch {
	case errors.Is(err, ErrUnknownBridge):
		return code(http.StatusNotFound, "unknown_bridge")
	case errors.Is(err, ErrUnknownPuppet), errors.Is(err, ErrPuppetNotFoundOnBlock):
		return code(http.StatusNotFound, "unknown_puppet")
	case errors.Is(err, ErrUnknownExternal):
		return code(http.StatusNotFound, "unknown_external_message")
	case errors.Is(err, messages.ErrNotBridgeMessage):
		return code(http.StatusNotFound, "unknown_message")
	case errors.Is(err, ErrInvalidPlatform):
		return code(http.StatusBadRequest, "invalid_platform")
	case errors.Is(err, ErrInvalidRemote):
		return code(http.StatusBadRequest, "invalid_remote")
	case errors.Is(err, ErrInvalidExternalUser):
		return code(http.StatusBadRequest, "invalid_external_user")
	case errors.Is(err, ErrInvalidExternalID):
		return code(http.StatusBadRequest, "invalid_external_message_id")
	case errors.Is(err, ErrInvalidPart):
		return code(http.StatusBadRequest, "invalid_part")
	case errors.Is(err, ErrInvalidProfileURL):
		return code(http.StatusBadRequest, "invalid_profile_url")
	case errors.Is(err, ErrInvalidConsent):
		return code(http.StatusBadRequest, "invalid_consent")
	case errors.Is(err, ErrInvalidState):
		return code(http.StatusBadRequest, "invalid_state")
	case errors.Is(err, ErrBridgeRoomOnly), errors.Is(err, messages.ErrBridgeRoom):
		return code(http.StatusBadRequest, "invalid_room")
	case errors.Is(err, ErrDriverUnsupported):
		return code(http.StatusBadRequest, "driver_unsupported")
	case errors.Is(err, ErrNotDriver):
		return code(http.StatusForbidden, "not_driver")
	case errors.Is(err, ErrPuppetBlocked):
		return code(http.StatusForbidden, "puppet_blocked")
	case errors.Is(err, ErrPuppetCannotSend):
		return code(http.StatusForbidden, "puppet_cannot_send")
	case errors.Is(err, ErrExternalEmoji):
		return code(http.StatusForbidden, "external_emoji")
	case errors.As(err, &ie):
		return code(http.StatusForbidden, "bridge_inactive", "state", ie.State, "state_reason", nilIfEmpty(ie.Reason))
	case errors.As(err, &pr):
		return code(http.StatusConflict, "private_room_ack_required", "audience", pr.Audience)
	case errors.As(err, &bl):
		return code(http.StatusConflict, "bridge_limit", "max", bl.Max, "scope", bl.Scope)
	case errors.Is(err, ErrExternalConflict):
		return code(http.StatusConflict, "external_message_conflict")
	case errors.Is(err, ErrSendInProgress):
		return code(http.StatusConflict, "send_in_progress")
	case errors.Is(err, ErrBridgeNotManagedHere):
		return code(http.StatusConflict, "managed_on_origin")
	case errors.Is(err, ErrBridgesUnavailable):
		return code(http.StatusServiceUnavailable, "bridges_unavailable")
	case errors.Is(err, spaces.ErrSpaceNotFound), errors.Is(err, spaces.ErrNotMember):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown space", "code": "unknown_space"})
	case errors.Is(err, messages.ErrRoomNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown room", "code": "unknown_room"})
	case errors.Is(err, messages.ErrInvalidReaction), errors.Is(err, messages.ErrTooManyReactions):
		return code(http.StatusBadRequest, "invalid_reaction")
	case errors.As(err, &slow):
		secs := slow.RetryAfter.Seconds()
		c.Set("Retry-After", strconv.Itoa(int(math.Ceil(secs))))
		return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{
			"error": "slowmode is on in this room", "code": "slowmode", "scope": "puppet",
			"retry_after": math.Round(secs*1000) / 1000,
		})
	case errors.Is(err, messages.ErrAutomod):
		if status, body, ok := messages.HTTPError(err); ok {
			return c.Status(status).JSON(body)
		}
	}
	return fail(c, err)
}

func nilIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func bridgeID(c fiber.Ctx) (int64, error) {
	v, err := id.Parse(c.Params("id"))
	if err != nil {
		return 0, ErrUnknownBridge
	}
	return v, nil
}

// pathParam is a route parameter decoded (Fiber leaves them percent-encoded).
func pathParam(c fiber.Ctx, key string) string {
	raw := c.Params(key)
	if v, err := url.PathUnescape(raw); err == nil {
		return v
	}
	return raw
}

// messageRef reads a driver route's message: `external/:ext` (with ?part=) or `:message_id`.
func messageRef(c fiber.Ctx) (MessageRef, error) {
	var ref MessageRef
	if p := strings.TrimSpace(c.Query("part")); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return ref, ErrInvalidPart
		}
		ref.Part = &n
	}
	if ext := pathParam(c, "ext"); ext != "" {
		ref.External = ext
		return ref, nil
	}
	mid, err := id.Parse(c.Params("message_id"))
	if err != nil {
		return ref, messages.ErrMessageNotFound
	}
	ref.MessageID = mid
	return ref, nil
}

// readJSON decodes an optional JSON body.
func readJSON(c fiber.Ctx, v interface{}) error {
	body := bytes.TrimSpace(c.Body())
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, v); err != nil {
		return errBadBody
	}
	return nil
}

// ---- management --------------------------------------------------------------------------------

type bridgeBody struct {
	Platform           string          `json:"platform"`
	PlatformName       string          `json:"platform_name"`
	Name               *string         `json:"name"`
	Avatar             json.RawMessage `json:"avatar"`
	Remote             json.RawMessage `json:"remote"`
	Settings           *SettingsPatch  `json:"settings"`
	State              *string         `json:"state"`
	AcknowledgePrivate bool            `json:"acknowledge_private"`
	Reason             string          `json:"reason"`
	RoomID             json.RawMessage `json:"room_id"`
	Driver             string          `json:"driver"`
}

// remoteFrom reads `remote`: an object, null (clear) or absent.
func remoteFrom(raw json.RawMessage) (r *Remote, clear bool, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, false, nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return nil, true, nil
	}
	var v Remote
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, ErrInvalidRemote
	}
	return &v, false, nil
}

// CreateBridge is POST /rooms/:id/bridges.
func (h *Handler) CreateBridge(c fiber.Ctx) error {
	roomID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	var b bridgeBody
	if err := readJSON(c, &b); err != nil {
		return badJSON(c)
	}
	if b.Driver != "" && b.Driver != DriverBot {
		return bridgeFail(c, ErrDriverUnsupported)
	}
	remote, _, err := remoteFrom(b.Remote)
	if err != nil {
		return bridgeFail(c, err)
	}
	avatar, _, _, err := avatarFrom(c, b.Avatar)
	if err != nil {
		return bridgeFail(c, err)
	}
	in := CreateBridgeInput{
		Platform: b.Platform, PlatformName: b.PlatformName, Avatar: avatar, Remote: remote,
		Settings: b.Settings, AcknowledgePrivate: b.AcknowledgePrivate, Reason: reasonOf(c, b.Reason),
	}
	if b.Name != nil {
		in.Name = *b.Name
	}
	created, err := h.svc.CreateBridge(c.Context(), auth.GetUser(c), roomID, in)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.Status(http.StatusCreated).JSON(h.svc.BridgeJSON(c.Context(), created))
}

// ListRoomBridges is GET /rooms/:id/bridges: what the room is bridged with, for anyone who can
// view it.
func (h *Handler) ListRoomBridges(c fiber.Ctx) error {
	roomID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	list, err := h.svc.ListRoomBridges(c.Context(), auth.GetUser(c), roomID)
	if err != nil {
		return bridgeFail(c, err)
	}
	out := make([]map[string]interface{}, 0, len(list))
	for i := range list {
		out = append(out, h.svc.BridgeSummary(c.Context(), &list[i]))
	}
	return c.JSON(out)
}

// GetBridge is GET /bridges/:id.
func (h *Handler) GetBridge(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	b, err := h.svc.GetBridge(c.Context(), auth.GetUser(c), bid)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(h.svc.BridgeJSON(c.Context(), b))
}

// PatchBridge is PATCH /bridges/:id.
func (h *Handler) PatchBridge(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b bridgeBody
	if err := readJSON(c, &b); err != nil {
		return badJSON(c)
	}
	if present(b.RoomID) {
		return bridgeFail(c, &UnsupportedFieldError{Field: "room_id"})
	}
	if b.Platform != "" {
		return bridgeFail(c, &UnsupportedFieldError{Field: "platform"})
	}
	in := PatchBridgeInput{Name: b.Name, Settings: b.Settings, State: b.State, AcknowledgePrivate: b.AcknowledgePrivate, Reason: reasonOf(c, b.Reason)}
	if in.Remote, in.ClearRemote, err = remoteFrom(b.Remote); err != nil {
		return bridgeFail(c, err)
	}
	if in.Avatar, in.ClearAvatar, _, err = avatarFrom(c, b.Avatar); err != nil {
		return bridgeFail(c, err)
	}
	updated, err := h.svc.PatchBridge(c.Context(), auth.GetUser(c), bid, in)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(h.svc.BridgeJSON(c.Context(), updated))
}

// DeleteBridge is DELETE /bridges/:id.
func (h *Handler) DeleteBridge(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b bridgeBody
	_ = readJSON(c, &b)
	if err := h.svc.DeleteBridge(c.Context(), auth.GetUser(c), bid, reasonOf(c, b.Reason)); err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ---- driving -----------------------------------------------------------------------------------

type sendBody struct {
	ExternalUser      *ExternalUser    `json:"external_user"`
	ExternalMessageID string           `json:"external_message_id"`
	Part              int              `json:"part"`
	Content           string           `json:"content"`
	Embeds            []messages.Embed `json:"embeds"`
	ReplyTo           *ReplyRef        `json:"reply_to"`
	AllowedMentions   *struct {
		RepliedUser *bool `json:"replied_user"`
	} `json:"allowed_mentions"`
	Poll        json.RawMessage `json:"poll"`
	Components  json.RawMessage `json:"components"`
	Attachments json.RawMessage `json:"attachments"`
}

// Send is POST /bridges/:id/messages (JSON, or multipart with payload_json and files[n]).
// ?wait=false answers 204; otherwise 200 with the message, its puppet_id, and duplicate /
// reply_dropped when they apply.
func (h *Handler) Send(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b sendBody
	var files []File
	if strings.HasPrefix(c.Get("Content-Type"), "multipart/form-data") {
		form, err := c.MultipartForm()
		if err != nil {
			return badJSON(c)
		}
		v := form.Value["payload_json"]
		if len(v) == 0 || json.Unmarshal([]byte(v[0]), &b) != nil {
			return badJSON(c)
		}
		files = readFiles(form)
	} else if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	if present(b.Poll) {
		return bridgeFail(c, &UnsupportedFieldError{Field: "poll"})
	}
	if b.ExternalUser == nil {
		return bridgeFail(c, ErrInvalidExternalUser)
	}
	in := BridgeSendInput{
		ExternalUser: *b.ExternalUser, ExternalMessageID: b.ExternalMessageID, Part: b.Part,
		Content: b.Content, Embeds: b.Embeds, ReplyTo: b.ReplyTo, Files: files,
	}
	if b.AllowedMentions != nil {
		f := false
		in.RepliedUser = &f
		if b.AllowedMentions.RepliedUser != nil {
			in.RepliedUser = b.AllowedMentions.RepliedUser
		}
	}
	res, err := h.svc.Send(c.Context(), auth.GetUser(c), bid, in)
	if err != nil {
		return bridgeFail(c, err)
	}
	if v := strings.ToLower(strings.TrimSpace(c.Query("wait"))); v == "false" || v == "0" {
		return c.SendStatus(http.StatusNoContent)
	}
	return c.JSON(h.sendResult(c, res))
}

func (h *Handler) sendResult(c fiber.Ctx, res *BridgeSendResult) map[string]interface{} {
	var out map[string]interface{}
	if res.Deleted {
		out = map[string]interface{}{"id": id.Format(res.Message.ID), "room_id": id.Format(res.Message.RoomID), "deleted": true}
	} else {
		out = h.msgs.MessageJSON(c.Context(), res.Message, nil)
	}
	out["puppet_id"] = id.Format(res.PuppetID)
	if res.Duplicate {
		out["duplicate"] = true
	}
	if res.ReplyDropped {
		out["reply_dropped"] = true
	}
	return out
}

type editBridgedBody struct {
	Content *string            `json:"content"`
	Embeds  messages.EmbedList `json:"embeds,omitzero"`
	Part    *int               `json:"part"`
}

// EditBridged is PATCH /bridges/:id/messages/external/:ext and /bridges/:id/messages/:message_id.
func (h *Handler) EditBridged(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	ref, err := messageRef(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b editBridgedBody
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	if b.Part != nil {
		ref.Part = b.Part
	}
	m, err := h.svc.Edit(c.Context(), auth.GetUser(c), bid, ref, BridgeEditInput{Content: b.Content, Embeds: b.Embeds})
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(h.msgs.MessageJSON(c.Context(), m, nil))
}

// DeleteBridged is DELETE /bridges/:id/messages/external/:ext (every part, or ?part=) and
// /bridges/:id/messages/:message_id.
func (h *Handler) DeleteBridged(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	ref, err := messageRef(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	if err := h.svc.DeleteBridged(c.Context(), auth.GetUser(c), bid, ref); err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

type reactBody struct {
	ExternalUser *ExternalUser `json:"external_user"`
}

func (h *Handler) react(c fiber.Ctx, remove bool) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	ref, err := messageRef(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b reactBody
	if err := readJSON(c, &b); err != nil {
		return badJSON(c)
	}
	_, err = h.svc.React(c.Context(), auth.GetUser(c), bid, ref, ReactInput{
		Emoji: pathParam(c, "emoji"), ExternalUserID: pathParam(c, "external_user_id"), ExternalUser: b.ExternalUser, Remove: remove,
	})
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// React is PUT .../reactions/:emoji/:external_user_id; Unreact the DELETE.
func (h *Handler) React(c fiber.Ctx) error   { return h.react(c, false) }
func (h *Handler) Unreact(c fiber.Ctx) error { return h.react(c, true) }

type linkBody struct {
	ExternalMessageID string `json:"external_message_id"`
	Part              int    `json:"part"`
}

// LinkCopy is PUT /bridges/:id/messages/:message_id/external.
func (h *Handler) LinkCopy(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	mid, err := id.Parse(c.Params("message_id"))
	if err != nil {
		return bridgeFail(c, messages.ErrMessageNotFound)
	}
	var b linkBody
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	if err := h.svc.LinkCopy(c.Context(), auth.GetUser(c), bid, mid, b.ExternalMessageID, b.Part); err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

func entryJSON(e MapEntry) map[string]interface{} {
	return map[string]interface{}{
		"message_id": id.Format(e.MessageID), "room_id": id.Format(e.RoomID), "part": e.Part,
		"direction": e.Direction, "external_message_id": e.ExternalMessageID,
	}
}

// ExternalLookup is GET /bridges/:id/messages/external/:ext: the first part's entry, and every
// part in `parts`.
func (h *Handler) ExternalLookup(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	entries, err := h.svc.ExternalLookup(c.Context(), auth.GetUser(c), bid, pathParam(c, "ext"))
	if err != nil {
		return bridgeFail(c, err)
	}
	out := entryJSON(entries[0])
	parts := make([]map[string]interface{}, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, entryJSON(e))
	}
	out["parts"] = parts
	return c.JSON(out)
}

// MessageLookup is GET /bridges/:id/messages/:message_id/external.
func (h *Handler) MessageLookup(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	mid, err := id.Parse(c.Params("message_id"))
	if err != nil {
		return bridgeFail(c, messages.ErrMessageNotFound)
	}
	entries, err := h.svc.MessageLookup(c.Context(), auth.GetUser(c), bid, mid)
	if err != nil {
		return bridgeFail(c, err)
	}
	out := make([]map[string]interface{}, 0, len(entries))
	for _, e := range entries {
		out = append(out, entryJSON(e))
	}
	return c.JSON(out)
}

// Backlog is GET /bridges/:id/messages?after=&limit=.
func (h *Handler) Backlog(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var after int64
	if v := strings.TrimSpace(c.Query("after")); v != "" {
		if after, err = id.Parse(v); err != nil {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid after"})
		}
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	list, next, err := h.svc.Backlog(c.Context(), auth.GetUser(c), bid, after, limit)
	if err != nil {
		return bridgeFail(c, err)
	}
	if c.Query("with_cursor") == "true" {
		page := fiber.Map{"messages": list, "next_after": nil}
		if next != 0 {
			page["next_after"] = id.Format(next)
		}
		return c.JSON(page)
	}
	return c.JSON(list)
}

// GetPuppet is GET /bridges/:id/puppets/:external_user_id.
func (h *Handler) GetPuppet(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	p, blocked, err := h.svc.GetPuppet(c.Context(), auth.GetUser(c), bid, pathParam(c, "external_user_id"))
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(PuppetJSON(p, blocked))
}

// PatchPuppet is PATCH /bridges/:id/puppets/:external_user_id: { name?, avatar_url?, bot?,
// profile_url? }.
func (h *Handler) PatchPuppet(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var xu ExternalUser
	if err := readJSON(c, &xu); err != nil {
		return badJSON(c)
	}
	p, blocked, err := h.svc.PatchPuppet(c.Context(), auth.GetUser(c), bid, pathParam(c, "external_user_id"), xu)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(PuppetJSON(p, blocked))
}

// ForgetPuppet is DELETE /bridges/:id/puppets/:external_user_id.
func (h *Handler) ForgetPuppet(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	if err := h.svc.ForgetPuppet(c.Context(), auth.GetUser(c), bid, pathParam(c, "external_user_id")); err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ---- moderation ------------------------------------------------------------------------------------

// ListBlocks is GET /bridges/:id/blocks (?before=<puppet_id>).
func (h *Handler) ListBlocks(c fiber.Ctx) error {
	bid, err := bridgeID(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var before int64
	if v := strings.TrimSpace(c.Query("before")); v != "" {
		before, _ = id.Parse(v)
	}
	list, err := h.svc.ListBlocks(c.Context(), auth.GetUser(c), bid, before)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(list)
}

func (h *Handler) blockTarget(c fiber.Ctx) (int64, int64, string, error) {
	bid, err := bridgeID(c)
	if err != nil {
		return 0, 0, "", err
	}
	pid, err := id.Parse(c.Params("puppet_id"))
	if err != nil {
		return 0, 0, "", ErrUnknownPuppet
	}
	var b struct {
		Reason string `json:"reason"`
	}
	_ = readJSON(c, &b)
	return bid, pid, reasonOf(c, b.Reason), nil
}

// BlockPuppet is PUT /bridges/:id/blocks/:puppet_id.
func (h *Handler) BlockPuppet(c fiber.Ctx) error {
	bid, pid, reason, err := h.blockTarget(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	if err := h.svc.BlockPuppet(c.Context(), auth.GetUser(c), bid, pid, reason); err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// UnblockPuppet is DELETE /bridges/:id/blocks/:puppet_id.
func (h *Handler) UnblockPuppet(c fiber.Ctx) error {
	bid, pid, reason, err := h.blockTarget(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	if err := h.svc.UnblockPuppet(c.Context(), auth.GetUser(c), bid, pid, reason); err != nil {
		return bridgeFail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ---- consent ---------------------------------------------------------------------------------------

// GetAccountConsent is GET /users/@me/bridge-consent: { default: "allow" | "deny" | null }.
func (h *Handler) GetAccountConsent(c fiber.Ctx) error {
	v, err := h.svc.AccountConsent(c.Context(), auth.GetUser(c))
	if err != nil {
		return bridgeFail(c, err)
	}
	var out interface{}
	if v != nil {
		out = *v
	}
	return c.JSON(fiber.Map{"default": out})
}

// PutAccountConsent is PUT /users/@me/bridge-consent { default: "allow" | "deny" | null }.
func (h *Handler) PutAccountConsent(c fiber.Ctx) error {
	var b struct {
		Default *string `json:"default"`
	}
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	v := ""
	if b.Default != nil {
		v = *b.Default
	}
	if err := h.svc.SetAccountConsent(c.Context(), auth.GetUser(c), v); err != nil {
		return bridgeFail(c, err)
	}
	var out interface{}
	if v != "" {
		out = v
	}
	return c.JSON(fiber.Map{"default": out})
}

func spaceParam(c fiber.Ctx) (int64, error) {
	v, err := id.Parse(c.Params("id"))
	if err != nil {
		return 0, spaces.ErrSpaceNotFound
	}
	return v, nil
}

// GetMySpaceConsent is GET /spaces/:id/members/@me/bridge-consent.
func (h *Handler) GetMySpaceConsent(c fiber.Ctx) error {
	sid, err := spaceParam(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	v, err := h.svc.MySpaceConsent(c.Context(), auth.GetUser(c), sid)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(v)
}

// PutMySpaceConsent is PUT /spaces/:id/members/@me/bridge-consent { state }.
func (h *Handler) PutMySpaceConsent(c fiber.Ctx) error {
	sid, err := spaceParam(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	v, err := h.svc.SetMySpaceConsent(c.Context(), auth.GetUser(c), sid, b.State)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(v)
}

// GetSpaceMode is GET /spaces/:id/bridge-consent: { mode }.
func (h *Handler) GetSpaceMode(c fiber.Ctx) error {
	sid, err := spaceParam(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	mode, err := h.svc.SpaceMode(c.Context(), auth.GetUser(c), sid)
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(fiber.Map{"mode": mode})
}

// PutSpaceMode is PUT /spaces/:id/bridge-consent { mode, reason? } (Manage Space).
func (h *Handler) PutSpaceMode(c fiber.Ctx) error {
	sid, err := spaceParam(c)
	if err != nil {
		return bridgeFail(c, err)
	}
	var b struct {
		Mode   string `json:"mode"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	mode, err := h.svc.SetSpaceMode(c.Context(), auth.GetUser(c), sid, b.Mode, reasonOf(c, b.Reason))
	if err != nil {
		return bridgeFail(c, err)
	}
	return c.JSON(fiber.Map{"mode": mode})
}
