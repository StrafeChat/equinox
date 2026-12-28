package users

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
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

var avatarMIME = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// profileImageKind is which profile image an upload replaces: "avatars" or "banners" (the
// Nebula key prefix), each with its own size cap.
type profileImageKind string

const (
	imageAvatar profileImageKind = "avatars"
	imageBanner profileImageKind = "banners"
)

// uploadProfileImage takes the multipart "file" field, stores it on Nebula under
// <kind>/<user id>/<random>.<ext>, points the user's avatar or banner at it and broadcasts
// USER_UPDATE. Shared by a person's own profile and by a bot's (edited by its owner). On
// failure it has already written the error response and returns nil.
func (h *Handler) uploadProfileImage(c fiber.Ctx, target *auth.User, kind profileImageKind) *auth.User {
	maxBytes := 0
	if h.cfg != nil {
		maxBytes = h.cfg.Nebula.AvatarMaxBytes
		if kind == imageBanner && h.cfg.Nebula.BannerMaxBytes > 0 {
			maxBytes = h.cfg.Nebula.BannerMaxBytes
		}
	}
	url := h.storeImage(c, string(kind), target.ID, maxBytes)
	if url == "" {
		return nil
	}
	upd := &auth.ProfileUpdate{}
	if kind == imageBanner {
		upd.Banner = &url
	} else {
		upd.Avatar = &url
	}
	h.releaseReplaced(c.Context(), target.ID, upd)
	updated, err := h.userRepo.UpdateProfile(c.Context(), target.ID, upd)
	if err != nil {
		if !errors.Is(err, profilemedia.ErrUnknown) {
			h.media().Release(c.Context(), target.ID, profilemedia.Slot(kind), url)
		}
		if errors.Is(err, profilemedia.ErrBusy) {
			_ = c.Status(http.StatusConflict).JSON(fiber.Map{"error": err.Error()})
			return nil
		}
		logger.Err("users", err, map[string]any{"user_id": target.ID})
		_ = c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
		return nil
	}
	if updated == nil {
		h.media().Release(c.Context(), target.ID, profilemedia.Slot(kind), url)
		_ = c.Status(http.StatusNotFound).JSON(fiber.Map{"error": "user not found"})
		return nil
	}
	h.broadcastUserProfile(c.Context(), updated)
	return updated
}

func (h *Handler) SetImageIndex(index profilemedia.Index) { h.images = index }
func (h *Handler) media() profilemedia.Store {
	if h.cfg == nil {
		return profilemedia.Store{}
	}
	return profilemedia.Store{Config: h.cfg.Nebula, Index: h.images}
}
func (h *Handler) releaseReplaced(ctx context.Context, id int64, p *auth.ProfileUpdate) {
	p.Replaced = func(old map[profilemedia.Slot]string) {
		for _, pair := range []struct {
			slot profilemedia.Slot
			next *string
		}{{profilemedia.Avatar, p.Avatar}, {profilemedia.Banner, p.Banner}} {
			if pair.next != nil && *pair.next != old[pair.slot] {
				h.media().Release(ctx, id, pair.slot, old[pair.slot])
			}
		}
	}
}

// storeImage takes the multipart "file" field (an image, at most maxBytes) and stores it on
// Nebula under <prefix>/<owner id>/<random>.<ext>, returning its public URL. On failure it
// has already written the error response and returns "".
func (h *Handler) storeImage(c fiber.Ctx, prefix string, ownerID int64, maxBytes int) string {
	if h.cfg == nil || strings.TrimSpace(h.cfg.Nebula.BaseURL) == "" || strings.TrimSpace(h.cfg.Nebula.UploadSecret) == "" {
		_ = c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"error": "image uploads are not configured"})
		return ""
	}
	publicBase := strings.TrimRight(strings.TrimSpace(h.cfg.Nebula.PublicURL), "/")
	if publicBase == "" {
		publicBase = strings.TrimRight(strings.TrimSpace(h.cfg.Nebula.BaseURL), "/")
	}
	fh, err := c.FormFile("file")
	if err != nil || fh == nil {
		_ = c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "missing file field"})
		return ""
	}
	if fh.Size <= 0 || fh.Size > int64(maxBytes) {
		_ = c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "invalid file size"})
		return ""
	}
	ext := strings.ToLower(path.Ext(fh.Filename))
	if ext == "" {
		ext = ".png"
	}
	mime := avatarMIME[ext]
	if mime == "" {
		_ = c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "unsupported image type (use jpg, png, gif, or webp)"})
		return ""
	}
	src, err := fh.Open()
	if err != nil {
		_ = c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "could not read file"})
		return ""
	}
	defer src.Close()

	if prefix == string(imageAvatar) || prefix == string(imageBanner) {
		url, err := h.media().Put(c.Context(), ownerID, profilemedia.Slot(prefix), ext, mime, src, fh.Size)
		if err != nil {
			logger.Err("users", err, map[string]any{"owner_id": ownerID})
			_ = c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "could not store image"})
		}
		return url
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		logger.Err("users", err, map[string]any{"owner_id": ownerID})
		_ = c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
		return ""
	}
	key := prefix + "/" + id.Format(ownerID) + "/" + hex.EncodeToString(suffix[:]) + ext
	if err := nebula.Put(c.Context(), h.cfg.Nebula.BaseURL, h.cfg.Nebula.UploadSecret, key, src, mime, fh.Size); err != nil {
		logger.Err("users", err, map[string]any{"owner_id": ownerID, "key": key})
		_ = c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "could not store image"})
		return ""
	}
	return publicBase + "/v1/" + key
}

// ownProfileJSON is the self view returned by the profile endpoints.
func ownProfileJSON(u *auth.User) fiber.Map {
	return fiber.Map{
		"id":              id.Format(u.ID),
		"email":           u.Email,
		"verified_email":  u.VerifiedEmail,
		"username":        u.Username,
		"display_name":    u.DisplayName,
		"bio":             u.Bio,
		"about_me":        u.AboutMe,
		"avatar":          u.Avatar,
		"banner":          u.Banner,
		"accent_color":    u.AccentColor,
		"pronouns":        u.Pronouns,
		"birthday_opt_in": u.BirthdayOptIn,
		"block_bot_pms":   u.BlockBotPMs,
		"birthday":        auth.BirthdayMMDD(u),
		"presence":        auth.ToPublicPresence(u.Presence, false),
	}
}
