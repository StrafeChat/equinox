package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"path"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/nebula"
)

var emojiMIME = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

func spaceEmojiToJSON(e *SpaceEmoji) fiber.Map {
	return fiber.Map{
		"id":         id.Format(e.ID),
		"space_id":   id.Format(e.SpaceID),
		"name":       e.Name,
		"url":        e.URL,
		"animated":   e.Animated,
		"creator_id": id.Format(e.CreatorID),
		"created_at": e.CreatedAt,
		"updated_at": e.UpdatedAt,
	}
}

func spaceEmojiRefToJSON(e *SpaceEmojiRef) fiber.Map {
	return fiber.Map{
		"id":       id.Format(e.ID),
		"space_id": id.Format(e.SpaceID),
		"name":     e.Name,
		"url":      e.URL,
		"animated": e.Animated,
	}
}

// ListEmojis GET /spaces/:id/emojis
func (h *Handler) ListEmojis(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	list, err := h.svc.ListEmojis(c.Context(), user.ID, spaceID)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	out := make([]fiber.Map, 0, len(list))
	for i := range list {
		out = append(out, spaceEmojiToJSON(&list[i]))
	}
	return c.JSON(out)
}

// ListMyEmojis GET /emojis - every custom emoji from every space the caller is in.
func (h *Handler) ListMyEmojis(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	list, err := h.svc.ListEmojisForUser(c.Context(), user.ID)
	if err != nil {
		return spaceError(c, err, map[string]any{"user_id": user.ID})
	}
	out := make([]fiber.Map, 0, len(list))
	for i := range list {
		out = append(out, spaceEmojiToJSON(&list[i]))
	}
	return c.JSON(out)
}

// GetEmojiByID GET /emojis/:emojiId - resolve an emoji used outside its home space.
func (h *Handler) GetEmojiByID(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	emojiID, err := id.Parse(c.Params("emojiId"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid emoji id"})
	}
	ref, err := h.svc.LookupEmoji(c.Context(), emojiID)
	if err != nil {
		return spaceError(c, err, map[string]any{"emoji_id": emojiID})
	}
	return c.JSON(spaceEmojiRefToJSON(ref))
}

// PostEmoji POST /spaces/:id/emojis (multipart: "file", "name"). Permission is checked
// before the upload so an unauthorised caller can't fill Nebula with images.
func (h *Handler) PostEmoji(c fiber.Ctx) error {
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
	name, err := ValidateEmojiName(c.FormValue("name"))
	if err != nil {
		return spaceError(c, err, nil)
	}
	fh, err := c.FormFile("file")
	if err != nil || fh == nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing file field"})
	}
	e, err := h.createEmojiFromUpload(c.Context(), user.ID, spaceID, name, fh)
	if err != nil {
		status, msg := h.emojiUploadError(err, spaceID)
		return c.Status(status).JSON(fiber.Map{"error": msg})
	}
	return c.Status(http.StatusCreated).JSON(spaceEmojiToJSON(e))
}

// emojiUploadRefusal is a file the upload refused before it reached Nebula (size, type,
// unreadable), or Nebula refusing to store it. Status and message go to the client as-is.
type emojiUploadRefusal struct {
	status  int
	message string
}

func (e *emojiUploadRefusal) Error() string { return e.message }

func (h *Handler) uploadsConfigured() bool {
	cfg := h.cfg
	return cfg != nil && strings.TrimSpace(cfg.Nebula.BaseURL) != "" && strings.TrimSpace(cfg.Nebula.UploadSecret) != ""
}

func (h *Handler) emojiMaxBytes() int {
	if h.cfg != nil && h.cfg.Nebula.EmojiMaxBytes > 0 {
		return h.cfg.Nebula.EmojiMaxBytes
	}
	return 512 * 1024
}

// createEmojiFromUpload checks one uploaded image, stores it in Nebula and records it as an
// emoji (CreateEmoji: permission, limit, unique name, event, federation, audit). The image is
// removed again when the record is refused. Shared by the single and the bulk route, so the
// two can never disagree on what an emoji may be. The caller has checked CanManageEmojis and
// the name already.
func (h *Handler) createEmojiFromUpload(ctx context.Context, actorID, spaceID int64, name string, fh *multipart.FileHeader) (*SpaceEmoji, error) {
	cfg := h.cfg
	maxBytes := h.emojiMaxBytes()
	if fh.Size <= 0 || fh.Size > int64(maxBytes) {
		return nil, &emojiUploadRefusal{http.StatusBadRequest, "emoji images must be under " + formatKB(maxBytes)}
	}
	ext := strings.ToLower(path.Ext(fh.Filename))
	mime := emojiMIME[ext]
	if mime == "" {
		return nil, &emojiUploadRefusal{http.StatusBadRequest, "unsupported image type (use png, jpg, gif, or webp)"}
	}
	src, err := fh.Open()
	if err != nil {
		return nil, &emojiUploadRefusal{http.StatusBadRequest, "could not read file"}
	}
	defer src.Close()

	emojiID := id.Next()
	key := "emojis/" + id.Format(spaceID) + "/" + id.Format(emojiID) + ext
	if err := nebula.Put(ctx, cfg.Nebula.BaseURL, cfg.Nebula.UploadSecret, key, src, mime, fh.Size); err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID, "key": key})
		return nil, &emojiUploadRefusal{http.StatusBadGateway, "could not store emoji"}
	}
	url := nebula.ObjectURL(cfg.Nebula.BaseURL, cfg.Nebula.PublicURL, key)
	e, err := h.svc.CreateEmoji(ctx, actorID, spaceID, emojiID, name, url, ext == ".gif")
	if err != nil {
		_ = nebula.Delete(ctx, cfg.Nebula.BaseURL, cfg.Nebula.UploadSecret, key)
		return nil, err
	}
	return e, nil
}

// emojiUploadError maps an error from createEmojiFromUpload to a status and message,
// logging the ones that are not the client's.
func (h *Handler) emojiUploadError(err error, spaceID int64) (int, string) {
	var refusal *emojiUploadRefusal
	if errors.As(err, &refusal) {
		return refusal.status, refusal.message
	}
	if status, msg, ok := HTTPError(err); ok {
		return status, msg
	}
	logger.Err("spaces", err, map[string]any{"space_id": spaceID})
	return http.StatusInternalServerError, "internal error"
}

// PatchEmoji PATCH /spaces/:id/emojis/:emojiId {"name": "..."}
func (h *Handler) PatchEmoji(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	emojiID, err := id.Parse(c.Params("emojiId"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid emoji id"})
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON"})
	}
	e, err := h.svc.RenameEmoji(c.Context(), user.ID, spaceID, emojiID, body.Name)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID, "emoji_id": emojiID})
	}
	return c.JSON(spaceEmojiToJSON(e))
}

// DeleteEmoji DELETE /spaces/:id/emojis/:emojiId
func (h *Handler) DeleteEmoji(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	emojiID, err := id.Parse(c.Params("emojiId"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid emoji id"})
	}
	e, err := h.svc.DeleteEmoji(c.Context(), user.ID, spaceID, emojiID)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID, "emoji_id": emojiID})
	}
	// Existing messages keep rendering the old URL until the blob is gone; that's the
	// intended "deleted emoji" behaviour (they fall back to :name:). An image that lives
	// on another instance's CDN (an emoji of a space hosted there) is theirs to remove.
	if h.cfg != nil && strings.TrimSpace(h.cfg.Nebula.BaseURL) != "" && ownsBlob(h.cfg.Nebula.BaseURL, h.cfg.Nebula.PublicURL, e.URL) {
		if key := nebula.KeyFromURL(e.URL); key != "" && emojiBlobKeyFor(spaceID, emojiID, key) {
			if err := nebula.Delete(c.Context(), h.cfg.Nebula.BaseURL, h.cfg.Nebula.UploadSecret, key); err != nil {
				logger.Err("spaces", err, map[string]any{"space_id": spaceID, "key": key})
			}
		}
	}
	return c.SendStatus(http.StatusNoContent)
}

// emojiBlobKeyFor reports whether key is the object this instance minted for the emoji
// ("emojis/<space>/<emoji><ext>", see PostEmoji). The URL on an emoji row can come from a
// peer, and only a key this instance named is this instance's to delete.
func emojiBlobKeyFor(spaceID, emojiID int64, key string) bool {
	prefix := "emojis/" + id.Format(spaceID) + "/" + id.Format(emojiID)
	if !strings.HasPrefix(key, prefix) {
		return false
	}
	rest := key[len(prefix):]
	return rest == "" || (strings.HasPrefix(rest, ".") && !strings.ContainsAny(rest[1:], "./"))
}

// ownsBlob reports whether a URL points at this instance's own CDN.
func ownsBlob(baseURL, publicURL, u string) bool {
	for _, base := range []string{publicURL, baseURL} {
		base = strings.TrimRight(strings.TrimSpace(base), "/")
		if base != "" && strings.HasPrefix(u, base+"/") {
			return true
		}
	}
	return false
}

func formatKB(bytes int) string {
	kb := bytes / 1024
	if kb%1024 == 0 && kb >= 1024 {
		return itoa(kb/1024) + " MB"
	}
	return itoa(kb) + " KB"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
