package spaces

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"path"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/StrafeChat/equinox/internal/id"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/nebula"
	"github.com/StrafeChat/equinox/internal/profilemedia"
)

var spaceIconMIME = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// PostSpaceIcon uploads an image to Nebula and sets the space icon. POST /spaces/:id/icon (multipart field "file").
func (h *Handler) PostSpaceIcon(c fiber.Ctx) error {
	return h.postSpaceImage(c, profilemedia.SpaceIcon)
}
func (h *Handler) PostSpaceBanner(c fiber.Ctx) error {
	return h.postSpaceImage(c, profilemedia.SpaceBanner)
}
func (h *Handler) postSpaceImage(c fiber.Ctx, slot profilemedia.Slot) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	cfg := h.cfg
	if cfg == nil || strings.TrimSpace(cfg.Nebula.BaseURL) == "" || strings.TrimSpace(cfg.Nebula.UploadSecret) == "" {
		return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "file uploads are not configured"})
	}
	publicBase := strings.TrimRight(strings.TrimSpace(cfg.Nebula.PublicURL), "/")
	if publicBase == "" {
		publicBase = strings.TrimRight(strings.TrimSpace(cfg.Nebula.BaseURL), "/")
	}

	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	// Permission first, upload second (same order as PostEmoji).
	if err := h.svc.CanManageSpace(c.Context(), user.ID, spaceID); err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}

	fh, err := c.FormFile("file")
	if err != nil || fh == nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing file field"})
	}
	if fh.Size <= 0 || fh.Size > int64(cfg.Nebula.AvatarMaxBytes) {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid file size"})
	}

	ext := strings.ToLower(path.Ext(fh.Filename))
	if ext == "" {
		ext = ".png"
	}
	mime := spaceIconMIME[ext]
	if mime == "" {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "unsupported image type (use jpg, png, gif, or webp)"})
	}

	src, err := fh.Open()
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "could not read file"})
	}
	defer src.Close()

	ctx := c.Context()
	origin, err := h.svc.repo.ImageOrigin(ctx, spaceID)
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	var raw, key string
	if origin == "" {
		raw, err = h.svc.images.Put(ctx, spaceID, slot, ext, mime, src, fh.Size)
	} else {
		// Mirrors retain their existing URLs. Only the origin knows whether the image
		// has been replaced. Never treat a forwarded object as a locally owned slot.
		var suffix [16]byte
		if _, err = rand.Read(suffix[:]); err == nil {
			key = string(slot) + "/" + id.Format(spaceID) + "/" + hex.EncodeToString(suffix[:]) + ext
			err = nebula.Put(ctx, cfg.Nebula.BaseURL, cfg.Nebula.UploadSecret, key, src, mime, fh.Size)
			raw = publicBase + "/v1/" + key
		}
	}
	if err != nil {
		logger.Err("spaces", err, map[string]any{"space_id": spaceID})
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "could not store image"})
	}
	sp, mayBeLive, err := h.svc.setSpaceImage(ctx, user.ID, spaceID, slot, raw, origin == "")
	if err != nil {
		if !mayBeLive {
			if origin == "" {
				h.svc.images.Release(ctx, spaceID, slot, raw)
			} else if delErr := nebula.Delete(ctx, cfg.Nebula.BaseURL, cfg.Nebula.UploadSecret, key); delErr != nil {
				logger.Err("spaces", delErr, map[string]any{"space_id": spaceID})
			}
		}
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	return c.JSON(spaceToJSON(sp))
}

// DeleteSpaceBanner removes the space banner. DELETE /spaces/:id/banner. Same gating as
// PostSpaceBanner; on a mirror the origin clears it.
func (h *Handler) DeleteSpaceBanner(c fiber.Ctx) error {
	user := auth.GetUser(c)
	if user == nil {
		return c.Status(http.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	spaceID, err := id.Parse(c.Params("id"))
	if err != nil {
		return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid space id"})
	}
	space, err := h.svc.UpdateSpaceBanner(c.Context(), user.ID, spaceID, "")
	if err != nil {
		return spaceError(c, err, map[string]any{"space_id": spaceID})
	}
	return c.JSON(spaceToJSON(space))
}
