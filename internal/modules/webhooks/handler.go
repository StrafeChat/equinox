package webhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/masquerade"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/messages"
)

// Serializer writes a message the way every message route does.
type Serializer interface {
	MessageJSON(ctx context.Context, m *messages.Message, reactions []messages.ReactionSummary) map[string]interface{}
}

// Handler is the webhooks HTTP surface (routes/webhooks.go mounts it).
type Handler struct {
	svc  *Service
	msgs Serializer
}

// NewHandler builds the handler.
func NewHandler(svc *Service, msgs Serializer) *Handler { return &Handler{svc: svc, msgs: msgs} }

// ---- errors -----------------------------------------------------------------------------

// Fail answers a webhooks error as the webhook routes do (the announcement routes share it).
func Fail(c fiber.Ctx, err error) error { return fail(c, err) }

// fail answers an error with a status and a stable code. create409 makes ErrRoomEncrypted the
// 409 of a create or move (an execute's encrypted room is messages.ErrWebhookEncrypted, 403).
func fail(c fiber.Ctx, err error) error {
	var pe *PermissionError
	var le *LimitError
	var ue *UnsupportedFieldError
	var re *RateLimitError
	var ne *masquerade.NameError
	var ee *messages.EmbedError
	switch {
	case errors.Is(err, ErrUnknownWebhook):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown webhook", "code": "unknown_webhook"})
	case errors.Is(err, ErrInvalidToken):
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "invalid webhook token", "code": "invalid_webhook_token"})
	case errors.As(err, &pe):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": pe.Error(), "code": "missing_permissions", "permission": pe.Permission})
	case errors.Is(err, ErrRoomEncrypted):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error(), "code": "room_encrypted"})
	case errors.Is(err, messages.ErrWebhookEncrypted):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "room_encrypted"})
	case errors.Is(err, ErrInvalidRoom), errors.Is(err, messages.ErrWebhookRoom):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": ErrInvalidRoom.Error(), "code": "invalid_room"})
	case errors.Is(err, ErrNotManaged):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error(), "code": "managed_on_origin"})
	case errors.As(err, &le):
		return c.Status(http.StatusConflict).JSON(fiber.Map{"error": le.Error(), "code": "webhook_limit", "max": le.Max, "scope": le.Scope})
	case errors.As(err, &ne):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": ne.Error(), "code": "invalid_name", "reason": ne.Reason})
	case errors.Is(err, ErrInvalidAvatar):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_avatar"})
	case errors.Is(err, ErrUploadsOff), errors.Is(err, messages.ErrUploadsDisabled):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "uploads_disabled"})
	case errors.As(err, &ue):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": ue.Error(), "code": "unsupported_field", "field": ue.Field})
	case errors.Is(err, messages.ErrInvalidAllowedMentions):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "invalid_allowed_mentions"})
	case errors.Is(err, messages.ErrEmptyMessage):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "empty_message"})
	case errors.As(err, &ee):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": ee.Error(), "code": "invalid_embed", "path": ee.Path})
	case errors.Is(err, ErrThreadNotInRoom):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "thread_not_in_room"})
	case errors.Is(err, messages.ErrThreadLocked):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "thread_locked"})
	case errors.Is(err, messages.ErrThreadArchived):
		return c.Status(http.StatusForbidden).JSON(fiber.Map{"error": err.Error(), "code": "thread_archived"})
	case errors.Is(err, messages.ErrMessageNotFound), errors.Is(err, messages.ErrRoomNotFound):
		return c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "unknown message", "code": "unknown_message"})
	case errors.Is(err, messages.ErrContentTooLong):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error(), "code": "content_too_long", "max": messages.MaxPlaintextRunes})
	case errors.Is(err, messages.ErrAttachmentTooLarge):
		return c.Status(http.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": err.Error(), "code": "file_too_large"})
	case errors.Is(err, messages.ErrTooManyAttachments), errors.Is(err, messages.ErrTooManyMentions),
		errors.Is(err, messages.ErrAttachmentNotFound), errors.Is(err, messages.ErrInvalidInput):
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	case errors.Is(err, messages.ErrAttachmentBadUpload):
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": err.Error()})
	case errors.As(err, &re):
		return rateLimited(c, re)
	}
	logger.Err("webhooks", err, nil)
	return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
}

// rateLimited is Discord's 429: retry_after in seconds (a float), the bucket in headers.
func rateLimited(c fiber.Ctx, re *RateLimitError) error {
	secs := re.RetryAfter.Seconds()
	c.Set("Retry-After", strconv.Itoa(int(math.Ceil(secs))))
	c.Set("X-RateLimit-Limit", strconv.Itoa(re.Limit))
	c.Set("X-RateLimit-Remaining", "0")
	c.Set("X-RateLimit-Reset-After", strconv.FormatFloat(secs, 'f', 3, 64))
	c.Set("X-RateLimit-Scope", re.Scope)
	return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{
		"error": "you are being rate limited", "code": "rate_limited",
		"retry_after": math.Round(secs*1000) / 1000, "scope": re.Scope, "global": false,
	})
}

func badJSON(c fiber.Ctx) error {
	return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON", "code": "invalid_body"})
}

// ---- credentials ------------------------------------------------------------------------

// authScheme splits the Authorization header.
func authScheme(c fiber.Ctx) (scheme, value string) {
	h := strings.TrimSpace(c.Get("Authorization"))
	scheme, value, _ = strings.Cut(h, " ")
	return scheme, strings.TrimSpace(value)
}

// clientKey is the caller's address for the failed-token budget (IPv6 by /64).
func clientKey(c fiber.Ctx) string {
	ip := net.ParseIP(c.IP())
	if ip == nil {
		return c.IP()
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}

// credential reads how a token route or an execute identifies itself: the token in the path,
// `Authorization: Webhook <token>`, or `Authorization: Bot <token>` of the owning bot.
func (h *Handler) credential(c fiber.Ctx) (Credential, error) {
	cred := Credential{ClientKey: clientKey(c), Token: c.Params("token")}
	if cred.Token != "" {
		return cred, nil
	}
	scheme, value := authScheme(c)
	switch scheme {
	case "Webhook":
		cred.Token = value
	case "Bot":
		u, err := middleware.ResolveBot(c.Context(), value)
		if err != nil {
			return cred, err
		}
		if u == nil {
			return cred, ErrInvalidToken
		}
		cred.Bot = u
	}
	if cred.Token == "" && cred.Bot == nil {
		return cred, ErrInvalidToken
	}
	return cred, nil
}

// TokenOr runs next as a token route when the request carries `Authorization: Webhook`, and
// otherwise passes it down the chain (RequireAuth, then the management handler). It is what
// lets GET/PATCH/DELETE /webhooks/:id serve both a manager and the webhook's own token.
func TokenOr(next fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		if scheme, _ := authScheme(c); scheme == "Webhook" {
			return next(c)
		}
		return c.Next()
	}
}

func webhookID(c fiber.Ctx) (int64, error) {
	v, err := id.Parse(c.Params("id"))
	if err != nil {
		return 0, ErrUnknownWebhook
	}
	return v, nil
}

func reasonOf(c fiber.Ctx, body string) string {
	if r := strings.TrimSpace(body); r != "" {
		return r
	}
	return strings.TrimSpace(c.Get("X-Audit-Log-Reason"))
}

// ---- management ----------------------------------------------------------------------------

type manageBody struct {
	Name         *string         `json:"name"`
	Avatar       json.RawMessage `json:"avatar"`
	RoomID       *string         `json:"room_id"`
	MassMentions *bool           `json:"mass_mentions"`
	Reason       string          `json:"reason"`
}

// avatarFrom reads the avatar of a create or patch: a data: URI in JSON (null clears it), or a
// multipart part named "avatar". set is false when the request says nothing about it.
func avatarFrom(c fiber.Ctx, raw json.RawMessage) (data []byte, clear, set bool, err error) {
	if fh, ferr := c.FormFile("avatar"); ferr == nil && fh != nil {
		f, err := fh.Open()
		if err != nil {
			return nil, false, false, ErrInvalidAvatar
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 16<<20))
		if err != nil {
			return nil, false, false, ErrInvalidAvatar
		}
		return b, false, true, nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, false, false, nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return nil, true, true, nil
	}
	var uri string
	if err := json.Unmarshal(raw, &uri); err != nil {
		return nil, false, false, ErrInvalidAvatar
	}
	if strings.TrimSpace(uri) == "" {
		return nil, true, true, nil
	}
	b, err := DecodeDataURI(uri)
	return b, false, true, err
}

// readManageBody reads JSON, or a multipart form whose payload_json (or plain fields) carry the
// same keys.
func readManageBody(c fiber.Ctx) (manageBody, error) {
	var b manageBody
	if strings.HasPrefix(c.Get("Content-Type"), "multipart/form-data") {
		form, err := c.MultipartForm()
		if err != nil {
			return b, errBadBody
		}
		if v := form.Value["payload_json"]; len(v) > 0 {
			if err := json.Unmarshal([]byte(v[0]), &b); err != nil {
				return b, errBadBody
			}
			return b, nil
		}
		if v := form.Value["name"]; len(v) > 0 {
			b.Name = &v[0]
		}
		if v := form.Value["room_id"]; len(v) > 0 {
			b.RoomID = &v[0]
		}
		if v := form.Value["mass_mentions"]; len(v) > 0 {
			on := v[0] == "true" || v[0] == "1"
			b.MassMentions = &on
		}
		if v := form.Value["reason"]; len(v) > 0 {
			b.Reason = v[0]
		}
		return b, nil
	}
	if len(bytes.TrimSpace(c.Body())) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return b, errBadBody
	}
	return b, nil
}

var errBadBody = errors.New("invalid body")

// Create is POST /rooms/:id/webhooks.
func (h *Handler) Create(c fiber.Ctx) error {
	user := auth.GetUser(c)
	roomID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	b, err := readManageBody(c)
	if err != nil {
		return badJSON(c)
	}
	if b.Name == nil {
		return fail(c, &masquerade.NameError{Reason: masquerade.ReasonEmpty})
	}
	avatar, _, _, err := avatarFrom(c, b.Avatar)
	if err != nil {
		return fail(c, err)
	}
	in := CreateInput{Name: *b.Name, Avatar: avatar, Reason: reasonOf(c, b.Reason)}
	if b.MassMentions != nil {
		in.MassMentions = *b.MassMentions
	}
	created, err := h.svc.Create(c.Context(), user, roomID, in)
	if err != nil {
		return fail(c, err)
	}
	return c.Status(http.StatusCreated).JSON(h.svc.JSON(c.Context(), created.Webhook, View{Creator: true, Token: created.Token}))
}

// ListRoom is GET /rooms/:id/webhooks.
func (h *Handler) ListRoom(c fiber.Ctx) error {
	roomID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid room id"})
	}
	list, err := h.svc.ListRoom(c.Context(), auth.GetUser(c), roomID)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSONList(c.Context(), list, View{Creator: true}))
}

// ListSpace is GET /spaces/:id/webhooks.
func (h *Handler) ListSpace(c fiber.Ctx) error {
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	list, err := h.svc.ListSpace(c.Context(), auth.GetUser(c), spaceID)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSONList(c.Context(), list, View{Creator: true}))
}

// Get is GET /webhooks/:id.
func (h *Handler) Get(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	wh, err := h.svc.Get(c.Context(), auth.GetUser(c), wid)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSON(c.Context(), wh, View{Creator: true}))
}

// Patch is PATCH /webhooks/:id.
func (h *Handler) Patch(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	b, err := readManageBody(c)
	if err != nil {
		return badJSON(c)
	}
	in := PatchInput{Name: b.Name, MassMentions: b.MassMentions, Reason: reasonOf(c, b.Reason)}
	if in.Avatar, in.ClearAvatar, _, err = avatarFrom(c, b.Avatar); err != nil {
		return fail(c, err)
	}
	if b.RoomID != nil {
		rid, err := id.Parse(*b.RoomID)
		if err != nil {
			return fail(c, ErrInvalidRoom)
		}
		in.RoomID = &rid
	}
	wh, err := h.svc.Patch(c.Context(), auth.GetUser(c), wid, in)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSON(c.Context(), wh, View{Creator: true}))
}

// Delete is DELETE /webhooks/:id.
func (h *Handler) Delete(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	b, _ := readManageBody(c)
	if err := h.svc.Delete(c.Context(), auth.GetUser(c), wid, reasonOf(c, b.Reason)); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ResetToken is POST /webhooks/:id/token.
func (h *Handler) ResetToken(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	b, _ := readManageBody(c)
	created, err := h.svc.ResetToken(c.Context(), auth.GetUser(c), wid, reasonOf(c, b.Reason))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSON(c.Context(), created.Webhook, View{Creator: true, Token: created.Token}))
}

// ---- token routes ---------------------------------------------------------------------------

// GetWithToken is GET /webhooks/:id/:token (or GET /webhooks/:id with Authorization: Webhook).
func (h *Handler) GetWithToken(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	wh, err := h.svc.GetWithToken(c.Context(), wid, cred)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSON(c.Context(), wh, View{}))
}

// PatchWithToken is PATCH /webhooks/:id/:token: name and avatar.
func (h *Handler) PatchWithToken(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	b, err := readManageBody(c)
	if err != nil {
		return badJSON(c)
	}
	if b.RoomID != nil {
		return fail(c, &UnsupportedFieldError{Field: "room_id"})
	}
	if b.MassMentions != nil {
		return fail(c, &UnsupportedFieldError{Field: "mass_mentions"})
	}
	in := PatchInput{Name: b.Name, Reason: reasonOf(c, b.Reason)}
	if in.Avatar, in.ClearAvatar, _, err = avatarFrom(c, b.Avatar); err != nil {
		return fail(c, err)
	}
	wh, err := h.svc.PatchWithToken(c.Context(), wid, cred, in)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.svc.JSON(c.Context(), wh, View{}))
}

// DeleteWithToken is DELETE /webhooks/:id/:token.
func (h *Handler) DeleteWithToken(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	b, _ := readManageBody(c)
	if err := h.svc.DeleteWithToken(c.Context(), wid, cred, reasonOf(c, b.Reason)); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}

// ---- execute ------------------------------------------------------------------------------

type executeBody struct {
	Content         string           `json:"content"`
	Username        string           `json:"username"`
	AvatarURL       string           `json:"avatar_url"`
	TTS             bool             `json:"tts"`
	Embeds          []messages.Embed `json:"embeds"`
	AllowedMentions json.RawMessage  `json:"allowed_mentions"`
	Flags           int64            `json:"flags"`
	Components      json.RawMessage  `json:"components"`
	Attachments     json.RawMessage  `json:"attachments"`
	Poll            json.RawMessage  `json:"poll"`
	ThreadName      *string          `json:"thread_name"`
	AppliedTags     json.RawMessage  `json:"applied_tags"`
}

func present(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// readFiles takes every multipart file part (files[0], files[1], file, ...) in name order.
func readFiles(form *multipart.Form) []File {
	if form == nil {
		return nil
	}
	keys := make([]string, 0, len(form.File))
	for k := range form.File {
		if strings.HasPrefix(k, "file") {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		ni, nj := fileIndex(keys[i]), fileIndex(keys[j])
		if ni != nj {
			return ni < nj
		}
		return keys[i] < keys[j]
	})
	var out []File
	for _, k := range keys {
		for _, fh := range form.File[k] {
			fh := fh
			out = append(out, File{
				Filename:    fh.Filename,
				ContentType: fh.Header.Get("Content-Type"),
				Size:        fh.Size,
				Open:        func() (io.ReadCloser, error) { return fh.Open() },
			})
		}
	}
	return out
}

// fileIndex is n of "files[n]" (-1 for any other name), so files[10] sorts after files[9].
func fileIndex(key string) int {
	if i := strings.Index(key, "["); i >= 0 && strings.HasSuffix(key, "]") {
		if n, err := strconv.Atoi(key[i+1 : len(key)-1]); err == nil {
			return n
		}
	}
	return -1
}

// readExecuteBody reads JSON, or multipart with payload_json (or plain form fields) and files.
func readExecuteBody(c fiber.Ctx) (executeBody, []File, error) {
	var b executeBody
	if strings.HasPrefix(c.Get("Content-Type"), "multipart/form-data") {
		form, err := c.MultipartForm()
		if err != nil {
			return b, nil, errBadBody
		}
		if v := form.Value["payload_json"]; len(v) > 0 {
			if err := json.Unmarshal([]byte(v[0]), &b); err != nil {
				return b, nil, errBadBody
			}
		} else {
			field := func(k string) string {
				if v := form.Value[k]; len(v) > 0 {
					return v[0]
				}
				return ""
			}
			b.Content, b.Username, b.AvatarURL = field("content"), field("username"), field("avatar_url")
			if f := field("flags"); f != "" {
				n, err := strconv.ParseInt(f, 10, 64)
				if err != nil {
					return b, nil, errBadBody
				}
				b.Flags = n
			}
			if am := field("allowed_mentions"); am != "" {
				b.AllowedMentions = json.RawMessage(am)
			}
		}
		return b, readFiles(form), nil
	}
	if err := json.Unmarshal(c.Body(), &b); err != nil {
		return b, nil, errBadBody
	}
	return b, nil, nil
}

func queryBool(c fiber.Ctx, key string) bool {
	v := strings.ToLower(strings.TrimSpace(c.Query(key)))
	return v == "true" || v == "1"
}

func threadParam(c fiber.Ctx) (*int64, error) {
	raw := strings.TrimSpace(c.Query("thread_id"))
	if raw == "" {
		return nil, nil
	}
	v, err := id.Parse(raw)
	if err != nil {
		return nil, ErrThreadNotInRoom
	}
	return &v, nil
}

// Execute is POST /webhooks/:id (Authorization: Webhook <token>, or the owning bot's Bot
// token) and POST /webhooks/:id/:token. ?wait=true answers 200 with the message, otherwise
// 204 (Discord's default).
func (h *Handler) Execute(c fiber.Ctx) error {
	// GitHub posts its own event format to whatever Payload URL it is given.
	if c.Get("X-GitHub-Event") != "" {
		return h.GitHub(c)
	}
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	b, files, err := readExecuteBody(c)
	if err != nil {
		return badJSON(c)
	}
	switch {
	case present(b.Poll):
		return fail(c, &UnsupportedFieldError{Field: "poll"})
	case b.ThreadName != nil:
		return fail(c, &UnsupportedFieldError{Field: "thread_name"})
	case present(b.AppliedTags):
		return fail(c, &UnsupportedFieldError{Field: "applied_tags"})
	}
	am, err := messages.ParseAllowedMentions(b.AllowedMentions)
	if err != nil {
		return fail(c, err)
	}
	thread, err := threadParam(c)
	if err != nil {
		return fail(c, err)
	}
	m, err := h.svc.Execute(c.Context(), wid, cred, ExecuteInput{
		Content: b.Content, Username: b.Username, AvatarURL: b.AvatarURL, Embeds: b.Embeds,
		AllowedMentions: am, Flags: b.Flags, ThreadID: thread, Files: files,
	})
	if err != nil {
		return fail(c, err)
	}
	if !queryBool(c, "wait") {
		return c.SendStatus(http.StatusNoContent)
	}
	return c.JSON(h.msgs.MessageJSON(c.Context(), m, nil))
}

func messageID(c fiber.Ctx) (int64, error) {
	v, err := id.Parse(c.Params("message_id"))
	if err != nil {
		return 0, messages.ErrMessageNotFound
	}
	return v, nil
}

// GetMessage is GET /webhooks/:id[/:token]/messages/:message_id.
func (h *Handler) GetMessage(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	mid, err := messageID(c)
	if err != nil {
		return fail(c, err)
	}
	thread, err := threadParam(c)
	if err != nil {
		return fail(c, err)
	}
	m, err := h.svc.GetMessage(c.Context(), wid, cred, mid, thread)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.msgs.MessageJSON(c.Context(), m, nil))
}

type editBody struct {
	Content         *string            `json:"content"`
	Embeds          messages.EmbedList `json:"embeds,omitzero"`
	AllowedMentions json.RawMessage    `json:"allowed_mentions"`
	Attachments     json.RawMessage    `json:"attachments"`
	Poll            json.RawMessage    `json:"poll"`
}

// keepList reads an edit's attachments array: [{"id": "..."}, ...] (Discord's shape) or bare ids.
func keepList(raw json.RawMessage) (*[]string, error) {
	if !present(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errBadBody
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		var obj struct {
			ID json.RawMessage `json:"id"`
		}
		var s string
		if json.Unmarshal(it, &s) == nil {
			ids = append(ids, s)
			continue
		}
		if json.Unmarshal(it, &obj) != nil || len(obj.ID) == 0 {
			return nil, errBadBody
		}
		v := strings.Trim(string(obj.ID), `"`)
		ids = append(ids, v)
	}
	return &ids, nil
}

// EditMessage is PATCH /webhooks/:id[/:token]/messages/:message_id.
func (h *Handler) EditMessage(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	mid, err := messageID(c)
	if err != nil {
		return fail(c, err)
	}
	thread, err := threadParam(c)
	if err != nil {
		return fail(c, err)
	}
	var b editBody
	var files []File
	if strings.HasPrefix(c.Get("Content-Type"), "multipart/form-data") {
		form, err := c.MultipartForm()
		if err != nil {
			return badJSON(c)
		}
		if v := form.Value["payload_json"]; len(v) > 0 {
			if err := json.Unmarshal([]byte(v[0]), &b); err != nil {
				return badJSON(c)
			}
		} else if v := form.Value["content"]; len(v) > 0 {
			b.Content = &v[0]
		}
		files = readFiles(form)
	} else if err := json.Unmarshal(c.Body(), &b); err != nil {
		return badJSON(c)
	}
	if present(b.Poll) {
		return fail(c, &UnsupportedFieldError{Field: "poll"})
	}
	am, err := messages.ParseAllowedMentions(b.AllowedMentions)
	if err != nil {
		return fail(c, err)
	}
	keep, err := keepList(b.Attachments)
	if err != nil {
		return badJSON(c)
	}
	m, err := h.svc.EditMessage(c.Context(), wid, cred, mid, thread, EditInput{
		Content: b.Content, Embeds: b.Embeds, AllowedMentions: am, Keep: keep, Files: files,
	})
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(h.msgs.MessageJSON(c.Context(), m, nil))
}

// DeleteMessage is DELETE /webhooks/:id[/:token]/messages/:message_id.
func (h *Handler) DeleteMessage(c fiber.Ctx) error {
	wid, err := webhookID(c)
	if err != nil {
		return fail(c, err)
	}
	cred, err := h.credential(c)
	if err != nil {
		return fail(c, err)
	}
	mid, err := messageID(c)
	if err != nil {
		return fail(c, err)
	}
	thread, err := threadParam(c)
	if err != nil {
		return fail(c, err)
	}
	if err := h.svc.DeleteMessage(c.Context(), wid, cred, mid, thread); err != nil {
		return fail(c, err)
	}
	return c.SendStatus(http.StatusNoContent)
}
